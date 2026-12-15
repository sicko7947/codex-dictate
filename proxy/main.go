// codex-dictate-proxy: local OpenAI-compatible /v1/audio/transcriptions shim that
// forwards audio to the ChatGPT (Codex) transcribe backend using the ChatGPT OAuth
// token from ~/.codex/auth.json.
//
// Why a proxy: Cloudflare in front of chatgpt.com rejects non-browser User-Agents
// (Voxtype's reqwest client => 403). Voxtype can't set a custom UA, so we terminate
// its request locally and re-issue with a real browser UA + the bearer token. The
// token is read fresh from auth.json per request, so Codex token refreshes are
// picked up automatically.
//
// Static build:  CGO_ENABLED=0 go build -ldflags "-s -w" -o codex-dictate-proxy .
// Listens on 127.0.0.1:8377 (override with CODEX_DICTATE_PROXY_HOST/PORT).
package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const browserUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Chrome/149.0.0.0 Safari/537.36"

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func authPath() string {
	if codexHome := os.Getenv("CODEX_HOME"); codexHome != "" {
		return filepath.Join(codexHome, "auth.json")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".codex", "auth.json")
}

// loadAuth reads the access token + account id fresh on every request.
func loadAuth() (token, accountID string, err error) {
	b, err := os.ReadFile(authPath())
	if err != nil {
		return "", "", err
	}
	var a struct {
		Tokens struct {
			AccessToken string `json:"access_token"`
			AccountID   string `json:"account_id"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(b, &a); err != nil {
		return "", "", err
	}
	return a.Tokens.AccessToken, a.Tokens.AccountID, nil
}

var upstreamURL = "https://chatgpt.com/backend-api/transcribe"
var httpClient = &http.Client{Timeout: 120 * time.Second}

// normalizePCM16WAV lifts a quiet/inconsistent mono PCM16 WAV to a target speech
// loudness (RMS ~ -18 dBFS) so Whisper gets a consistent level. It only boosts
// (never attenuates), caps the gain so near-silence/noise isn't blown up, and
// guards the peak against clipping. On any parse problem it returns the input
// untouched — never break the pipeline for the sake of a tweak.
func normalizePCM16WAV(b []byte) []byte {
	if os.Getenv("CODEX_DICTATE_PROXY_NO_NORMALIZE") != "" {
		return b
	}
	if len(b) < 44 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return b
	}
	// Find the "data" chunk (skip fmt/LIST/etc).
	off := 12
	dataStart, dataLen := -1, 0
	for off+8 <= len(b) {
		id := string(b[off : off+4])
		sz := int(b[off+4]) | int(b[off+5])<<8 | int(b[off+6])<<16 | int(b[off+7])<<24
		body := off + 8
		if id == "data" {
			dataStart = body
			dataLen = sz
			break
		}
		off = body + sz + (sz & 1) // chunks are word-aligned
	}
	if dataStart < 0 || dataLen <= 0 || dataStart+dataLen > len(b) {
		return b
	}
	n := dataLen / 2
	if n == 0 {
		return b
	}
	get := func(i int) int16 { return int16(uint16(b[dataStart+2*i]) | uint16(b[dataStart+2*i+1])<<8) }

	var sumSq float64
	peak := 0
	for i := 0; i < n; i++ {
		s := int(get(i))
		if s < 0 {
			s = -s
		}
		if s > peak {
			peak = s
		}
		v := float64(int(get(i)))
		sumSq += v * v
	}
	if peak == 0 {
		return b
	}
	rms := math.Sqrt(sumSq / float64(n))
	if rms < 1 {
		return b
	}
	const targetRMS = 4129.0 // ~ -18 dBFS for 16-bit
	const maxGain = 8.0      // ~ +18 dB ceiling so noise floor isn't amplified
	const peakCeil = 32440.0 // ~ -0.1 dBFS
	gain := targetRMS / rms
	if gain <= 1.0 {
		return b // already loud enough; leave it
	}
	if gain > maxGain {
		gain = maxGain
	}
	if float64(peak)*gain > peakCeil {
		gain = peakCeil / float64(peak)
	}
	if gain <= 1.0 {
		return b
	}
	for i := 0; i < n; i++ {
		v := float64(get(i)) * gain
		if v > 32767 {
			v = 32767
		} else if v < -32768 {
			v = -32768
		}
		s := int16(v)
		b[dataStart+2*i] = byte(uint16(s))
		b[dataStart+2*i+1] = byte(uint16(s) >> 8)
	}
	return b
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func handle(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, 200, map[string]string{
			"status":           "ok",
			"upstream":         upstreamURL,
			"streaming":        streamMode(),
			"stream_websocket": streamWebsocketURL,
		})
		return
	}
	if r.Method != http.MethodPost || !strings.Contains(r.URL.Path, "audio/transcriptions") {
		writeJSON(w, 404, map[string]string{"error": "unknown path"})
		return
	}

	// Parse the inbound multipart to pull the file part (+ optional language).
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad content-type: " + err.Error()})
		return
	}
	mr := multipart.NewReader(r.Body, params["boundary"])

	var fileName, fileCT string
	var fileBytes []byte
	var language string
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": "multipart: " + err.Error()})
			return
		}
		switch p.FormName() {
		case "file":
			fileName = p.FileName()
			if fileName == "" {
				fileName = "audio.wav"
			}
			fileCT = p.Header.Get("Content-Type")
			fileBytes, _ = io.ReadAll(p)
		case "language":
			b, _ := io.ReadAll(p)
			language = strings.TrimSpace(string(b))
		}
		_ = p.Close()
	}
	if len(fileBytes) == 0 {
		writeJSON(w, 400, map[string]string{"error": "no file part"})
		return
	}

	// Lift quiet/inconsistent capture (e.g. Bluetooth HFP mic) to a steady level.
	if strings.Contains(fileCT, "wav") || strings.HasSuffix(strings.ToLower(fileName), ".wav") {
		fileBytes = normalizePCM16WAV(fileBytes)
	}

	// Debug: dump the exact audio we forward upstream (set CODEX_DICTATE_PROXY_DEBUG_DIR).
	if dir := os.Getenv("CODEX_DICTATE_PROXY_DEBUG_DIR"); dir != "" {
		ext := filepath.Ext(fileName)
		if ext == "" {
			ext = ".bin"
		}
		dst := filepath.Join(dir, "codex-dictate-last"+ext)
		_ = os.WriteFile(dst, fileBytes, 0o600)
		log.Printf("[proxy] recv file=%s ct=%s bytes=%d lang=%q -> %s",
			fileName, fileCT, len(fileBytes), language, dst)
	}

	token, accountID, err := loadAuth()
	if err != nil {
		writeJSON(w, 502, map[string]string{"error": "auth.json: " + err.Error()})
		return
	}

	if mode := streamMode(); mode != "buffered" {
		pcm, sampleRate, eligible, prepErr := streamingAudio(fileBytes, fileCT, fileName, language)
		if prepErr != nil {
			if mode == "streaming" {
				writeJSON(w, 502, map[string]string{"error": "streaming: " + prepErr.Error()})
				return
			}
			log.Printf("[proxy] streaming unavailable; using buffered path: %v", prepErr)
		} else if eligible {
			text, streamErr := transcribeStreaming(r.Context(), pcm, sampleRate, token, accountID)
			if streamErr == nil {
				log.Printf("[proxy] streaming transcription completed sample_rate=%d pcm_bytes=%d text_chars=%d", sampleRate, len(pcm), len([]rune(text)))
				writeJSON(w, http.StatusOK, map[string]string{"text": text})
				return
			}
			if mode == "streaming" {
				writeJSON(w, 502, map[string]string{"error": "streaming: " + streamErr.Error()})
				return
			}
			log.Printf("[proxy] streaming failed; using buffered fallback: %v", streamErr)
		}
	}

	// Rebuild a fresh multipart body for the upstream request.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := createFilePart(mw, fileName, fileCT)
	_, _ = fw.Write(fileBytes)
	if language != "" && !strings.EqualFold(language, "auto") {
		_ = mw.WriteField("language", language)
	}
	_ = mw.Close()

	resp, out, err := doUpstreamRequest(upstreamRequest{
		contentType:      mw.FormDataContentType(),
		body:             body.Bytes(),
		token:            token,
		chatGPTAccountID: accountID,
	})
	if err != nil {
		writeJSON(w, 502, map[string]string{"error": "upstream: " + err.Error()})
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		log.Printf("[proxy] upstream status=%d bytes=%d preview=%q",
			resp.StatusCode, len(out), preview(out, 300))
	}

	// Pass body straight through; Voxtype expects {"text": "..."}.
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(out)
}

type upstreamRequest struct {
	url              string
	contentType      string
	body             []byte
	token            string
	chatGPTAccountID string
	client           *http.Client
	maxAttempts      int
	baseDelay        time.Duration
}

func doUpstreamRequest(in upstreamRequest) (*http.Response, []byte, error) {
	if in.url == "" {
		in.url = upstreamURL
	}
	if in.client == nil {
		in.client = httpClient
	}
	if in.maxAttempts <= 0 {
		in.maxAttempts = envInt("CODEX_DICTATE_PROXY_RETRY_ATTEMPTS", 3)
	}
	if in.maxAttempts < 1 {
		in.maxAttempts = 1
	}
	if in.baseDelay <= 0 {
		in.baseDelay = time.Duration(envInt("CODEX_DICTATE_PROXY_RETRY_BASE_MS", 250)) * time.Millisecond
	}

	var lastResp *http.Response
	var lastBody []byte
	var lastErr error
	for attempt := 1; attempt <= in.maxAttempts; attempt++ {
		req, _ := http.NewRequest(http.MethodPost, in.url, bytes.NewReader(in.body))
		req.Header.Set("Content-Type", in.contentType)
		req.Header.Set("Authorization", "Bearer "+in.token)
		req.Header.Set("User-Agent", env("CODEX_DICTATE_BROWSER_UA", browserUA))
		req.Header.Set("Accept", "application/json, text/plain, */*")
		req.Header.Set("Accept-Language", "en-US,en;q=0.9")
		req.Header.Set("Origin", "https://chatgpt.com")
		req.Header.Set("Referer", "https://chatgpt.com/")
		req.Header.Set("sec-ch-ua", `"Google Chrome";v="149", "Chromium";v="149", "Not_A Brand";v="24"`)
		req.Header.Set("sec-ch-ua-mobile", "?0")
		req.Header.Set("sec-ch-ua-platform", `"macOS"`)
		if in.chatGPTAccountID != "" {
			req.Header.Set("chatgpt-account-id", in.chatGPTAccountID)
		}

		resp, err := in.client.Do(req)
		if err != nil {
			lastErr = err
			if attempt < in.maxAttempts {
				sleepBeforeRetry(attempt, in.baseDelay, nil)
				continue
			}
			return nil, nil, err
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		lastResp = resp
		lastBody = body
		if !retryableStatus(resp.StatusCode) || attempt == in.maxAttempts {
			return resp, body, nil
		}
		log.Printf("[proxy] upstream transient status=%d attempt=%d/%d preview=%q",
			resp.StatusCode, attempt, in.maxAttempts, preview(body, 300))
		sleepBeforeRetry(attempt, in.baseDelay, resp)
	}
	return lastResp, lastBody, lastErr
}

func retryableStatus(code int) bool {
	switch code {
	case http.StatusRequestTimeout, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func sleepBeforeRetry(attempt int, base time.Duration, resp *http.Response) {
	if resp != nil {
		if d, ok := retryAfter(resp.Header.Get("Retry-After")); ok {
			time.Sleep(d)
			return
		}
	}
	time.Sleep(base * time.Duration(1<<(attempt-1)))
}

func retryAfter(v string) (time.Duration, bool) {
	if v == "" {
		return 0, false
	}
	if seconds, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		d := time.Until(t)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

func preview(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "..."
}

// createFilePart writes a file part while preserving the original Content-Type
// (multipart.CreateFormFile hardcodes application/octet-stream).
func createFilePart(mw *multipart.Writer, name, ct string) (io.Writer, error) {
	h := make(map[string][]string)
	h["Content-Disposition"] = []string{
		`form-data; name="file"; filename="` + name + `"`,
	}
	if ct == "" {
		ct = "application/octet-stream"
	}
	h["Content-Type"] = []string{ct}
	return mw.CreatePart(h)
}

func main() {
	addr := env("CODEX_DICTATE_PROXY_HOST", "127.0.0.1") + ":" + env("CODEX_DICTATE_PROXY_PORT", "8377")
	httpClient.Timeout = time.Duration(envInt("CODEX_DICTATE_PROXY_TIMEOUT", 900)) * time.Second
	http.HandleFunc("/", handle)
	log.Printf("[proxy] listening on http://%s -> %s", addr, upstreamURL)
	log.Fatal(http.ListenAndServe(addr, nil))
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}
