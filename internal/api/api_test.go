package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RainbowCockroach/table-server/internal/store"
)

const (
	testKey     = "devkey"
	testMaxSize = 1 << 20
	testTTL     = time.Minute
	testStall   = time.Minute
)

func newTestServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	for _, sub := range []string{"store", "tmp"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.Open(dir, store.Config{TTL: testTTL, StallTimeout: testStall, UploadIdleTimeout: time.Hour})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	return New(Config{APIKey: testKey, MaxFileSize: testMaxSize}, st, slog.New(slog.DiscardHandler))
}

// do issues a request against the server; an empty key means no header at all.
func do(t *testing.T, s *Server, method, path, key string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// Conformance scenario 01: the key gates everything and failure is a bare 401.
func TestAuth(t *testing.T) {
	s := newTestServer(t)

	tests := []struct {
		name       string
		authHeader string
		setHeader  bool
		want       int
	}{
		{"no header", "", false, http.StatusUnauthorized},
		{"empty header", "", true, http.StatusUnauthorized},
		{"wrong key", "Bearer definitely-wrong", true, http.StatusUnauthorized},
		{"key prefix only", "Bearer dev", true, http.StatusUnauthorized},
		{"no scheme", testKey, true, http.StatusUnauthorized},
		{"wrong scheme", "Basic " + testKey, true, http.StatusUnauthorized},
		{"valid key", "Bearer " + testKey, true, http.StatusOK},
		{"lowercase scheme", "bearer " + testKey, true, http.StatusOK},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, prefix+"/files", nil)
			if tc.setHeader {
				req.Header.Set("Authorization", tc.authHeader)
			}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)

			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			if tc.want == http.StatusUnauthorized {
				if body, _ := io.ReadAll(rec.Body); len(body) != 0 {
					t.Errorf("401 must have no body, got %q", body)
				}
			}
		})
	}
}

// Unknown paths are gated too — an unauthenticated caller cannot probe them.
func TestAuthGatesUnknownPaths(t *testing.T) {
	s := newTestServer(t)

	if rec := do(t, s, http.MethodGet, "/api/v1/nope", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("unknown path without key = %d, want 401", rec.Code)
	}
	if rec := do(t, s, http.MethodGet, "/api/v1/nope", testKey); rec.Code != http.StatusNotFound {
		t.Errorf("unknown path with key = %d, want 404", rec.Code)
	}
}

// An empty listing must still be a JSON array — never null.
func TestListFilesEmpty(t *testing.T) {
	s := newTestServer(t)
	rec := do(t, s, http.MethodGet, prefix+"/files", testKey)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	var files []fileView
	body := rec.Body.Bytes()
	if err := json.Unmarshal(body, &files); err != nil {
		t.Fatalf("body %q is not a JSON array: %v", body, err)
	}
	if files == nil {
		t.Errorf("body %q decoded to null, want []", body)
	}
	if len(files) != 0 {
		t.Errorf("listing = %v, want empty", files)
	}
}

// Errors use the contract's shape: {"error": "..."}.
func TestErrorShape(t *testing.T) {
	s := newTestServer(t)
	rec := do(t, s, http.MethodGet, "/api/v1/nope", testKey)

	var payload map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("error body %q is not JSON: %v", rec.Body.Bytes(), err)
	}
	if payload["error"] == "" {
		t.Errorf("error body %q has no non-empty \"error\" field", rec.Body.Bytes())
	}
}
