package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAuthPathHonorsCodexHome(t *testing.T) {
	t.Setenv("CODEX_HOME", "/tmp/custom-codex-home")
	if got, want := authPath(), "/tmp/custom-codex-home/auth.json"; got != want {
		t.Fatalf("authPath() = %q, want %q", got, want)
	}

	t.Setenv("CODEX_HOME", "")
	home, _ := os.UserHomeDir()
	if got, want := authPath(), filepath.Join(home, ".codex", "auth.json"); got != want {
		t.Fatalf("authPath() = %q, want %q", got, want)
	}
}

func TestDoUpstreamRequestRetriesTransientStatus(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"text":"ok"}`)
	}))
	defer srv.Close()

	resp, body, err := doUpstreamRequest(upstreamRequest{
		url:         srv.URL,
		contentType: "multipart/form-data; boundary=test",
		body:        []byte("body"),
		token:       "token",
		client:      srv.Client(),
		maxAttempts: 2,
		baseDelay:   time.Nanosecond,
	})
	if err != nil {
		t.Fatalf("doUpstreamRequest returned error: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if string(body) != `{"text":"ok"}` {
		t.Fatalf("body = %q", body)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}

func TestDoUpstreamRequestDoesNotRetryPermanentStatus(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer srv.Close()

	resp, _, err := doUpstreamRequest(upstreamRequest{
		url:         srv.URL,
		contentType: "multipart/form-data; boundary=test",
		body:        []byte("body"),
		token:       "token",
		client:      srv.Client(),
		maxAttempts: 3,
		baseDelay:   time.Nanosecond,
	})
	if err != nil {
		t.Fatalf("doUpstreamRequest returned error: %v", err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusForbidden)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
}
