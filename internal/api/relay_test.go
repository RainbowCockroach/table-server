package api

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// newLiveServer runs the API over a real socket: a live-relay body streams
// while the handler is still running, which a ResponseRecorder cannot express.
func newLiveServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	s := newTestServer(t)
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	return s, ts
}

func liveGet(t *testing.T, ts *httptest.Server, id string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, ts.URL+prefix+"/files/"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testKey)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("live GET: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// Conformance scenario 08: a download started mid-upload answers with the full
// declared Content-Length, streams the committed bytes at once, waits for the
// rest, and ends byte-identical when the upload finalizes.
func TestLiveRelayDownload(t *testing.T) {
	s, ts := newLiveServer(t)
	data := randomBytes(t, 128<<10)
	sum := sha256Hex(data)
	half := len(data) / 2

	id := createSession(t, s, "live.bin", len(data), sum)
	if rec := patch(t, s, id, 0, data[:half]); rec.Code != http.StatusNoContent {
		t.Fatalf("first half = %d, want 204", rec.Code)
	}

	resp := liveGet(t, ts, id)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("live download = %d, want 200", resp.StatusCode)
	}
	if resp.ContentLength != int64(len(data)) {
		t.Fatalf("Content-Length = %d, want the declared size %d", resp.ContentLength, len(data))
	}
	if got := resp.Header.Get("X-Checksum-SHA256"); got != sum {
		t.Errorf("X-Checksum-SHA256 = %q, want %q", got, sum)
	}

	first := make([]byte, half)
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("read committed half: %v", err)
	}
	if !bytes.Equal(first, data[:half]) {
		t.Error("committed half differs from uploaded bytes")
	}
	// The stream delivered the committed half while the session is still open.
	if rec := request(t, s, http.MethodHead, prefix+"/uploads/"+id, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("session gone while the live download waits: %d", rec.Code)
	}

	if rec := patch(t, s, id, half, data[half:]); rec.Code != http.StatusOK {
		t.Fatalf("finalizing half = %d, want 200", rec.Code)
	}
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("drain after finalize: %v", err)
	}
	if !bytes.Equal(append(first, rest...), data) {
		t.Error("live download differs from uploaded bytes")
	}

	if rec := ack(t, s, id, sum); rec.Code != http.StatusNoContent {
		t.Errorf("ack after live download = %d, want 204", rec.Code)
	}
}

// Ranges on an uploading file are honored only within committed bytes; at or
// beyond the frontier is 416 (contract; the client just retries later).
func TestLiveRelayRange(t *testing.T) {
	s := newTestServer(t)
	data := randomBytes(t, 4096)
	id := createSession(t, s, "ranged-live.bin", len(data), sha256Hex(data))
	if rec := patch(t, s, id, 0, data[:1000]); rec.Code != http.StatusNoContent {
		t.Fatalf("partial upload = %d, want 204", rec.Code)
	}

	within := get(t, s, id, map[string]string{"Range": "bytes=200-999"})
	if within.Code != http.StatusPartialContent {
		t.Fatalf("range within committed = %d, want 206", within.Code)
	}
	if got, want := within.Header().Get("Content-Range"), fmt.Sprintf("bytes 200-999/%d", len(data)); got != want {
		t.Errorf("Content-Range = %q, want %q", got, want)
	}
	if !bytes.Equal(within.Body.Bytes(), data[200:1000]) {
		t.Error("ranged live bytes differ from uploaded bytes")
	}

	for _, start := range []int{1000, 2000} {
		beyond := get(t, s, id, map[string]string{"Range": fmt.Sprintf("bytes=%d-", start)})
		if beyond.Code != http.StatusRequestedRangeNotSatisfiable {
			t.Errorf("range from %d with 1000 committed = %d, want 416", start, beyond.Code)
		}
		if got, want := beyond.Header().Get("Content-Range"), fmt.Sprintf("bytes */%d", len(data)); got != want {
			t.Errorf("416 Content-Range = %q, want %q", got, want)
		}
	}
}

// Aborting the session cuts a waiting live download short of its declared
// Content-Length; the id then answers 410 (or 404 once fully gone).
func TestLiveRelayAbortCutsDownload(t *testing.T) {
	s, ts := newLiveServer(t)
	data := randomBytes(t, 64<<10)
	half := len(data) / 2

	id := createSession(t, s, "aborted-live.bin", len(data), sha256Hex(data))
	if rec := patch(t, s, id, 0, data[:half]); rec.Code != http.StatusNoContent {
		t.Fatalf("first half = %d, want 204", rec.Code)
	}

	resp := liveGet(t, ts, id)
	first := make([]byte, half)
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("read committed half: %v", err)
	}

	if rec := request(t, s, http.MethodDelete, prefix+"/uploads/"+id, nil, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("abort = %d, want 204", rec.Code)
	}
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Error("aborted live download ended with a clean EOF, want a cut stream")
	}

	rec := get(t, s, id, nil)
	if rec.Code != http.StatusGone && rec.Code != http.StatusNotFound {
		t.Errorf("download after abort = %d, want 410 or 404", rec.Code)
	}
	if _, ok := findFile(t, s, id); ok {
		t.Error("aborted session still listed")
	}
}
