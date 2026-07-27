package api

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func uploadFile(t *testing.T, s *Server, name string, data []byte) string {
	t.Helper()
	id := createSession(t, s, name, len(data), sha256Hex(data))
	if rec := patch(t, s, id, 0, data); rec.Code != http.StatusOK {
		t.Fatalf("upload = %d (%s), want 200", rec.Code, rec.Body)
	}
	return id
}

func get(t *testing.T, s *Server, id string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	return request(t, s, http.MethodGet, prefix+"/files/"+id, nil, headers)
}

func ack(t *testing.T, s *Server, id, sum string) *httptest.ResponseRecorder {
	t.Helper()
	return request(t, s, http.MethodPost, prefix+"/files/"+id+"/ack",
		[]byte(fmt.Sprintf(`{"sha256":%q}`, sum)), nil)
}

// Conformance scenario 02: download is byte-identical and carries the headers
// the client verifies against (rule 6).
func TestDownloadFull(t *testing.T) {
	s := newTestServer(t)
	data := randomBytes(t, 64<<10)
	id := uploadFile(t, s, "full.bin", data)

	rec := get(t, s, id, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("download = %d (%s), want 200", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("X-Checksum-SHA256"); got != sha256Hex(data) {
		t.Errorf("X-Checksum-SHA256 = %q, want %q", got, sha256Hex(data))
	}
	if got := rec.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Errorf("Accept-Ranges = %q, want bytes", got)
	}
	if got := rec.Header().Get("Content-Disposition"); got != "attachment; filename=full.bin" {
		t.Errorf("Content-Disposition = %q", got)
	}
	if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(data)) {
		t.Errorf("Content-Length = %q, want %d", got, len(data))
	}
	if !bytes.Equal(rec.Body.Bytes(), data) {
		t.Error("downloaded bytes differ from uploaded bytes")
	}
}

// Conformance scenario 05: ranged parts stitch back into the exact file, and a
// range beyond EOF is 416.
func TestDownloadRange(t *testing.T) {
	s := newTestServer(t)
	data := randomBytes(t, 32<<10)
	id := uploadFile(t, s, "ranged.bin", data)
	cut := len(data) / 3

	first := get(t, s, id, map[string]string{"Range": fmt.Sprintf("bytes=0-%d", cut-1)})
	if first.Code != http.StatusPartialContent {
		t.Fatalf("first range = %d (%s), want 206", first.Code, first.Body)
	}
	if got, want := first.Header().Get("Content-Range"), fmt.Sprintf("bytes 0-%d/%d", cut-1, len(data)); got != want {
		t.Errorf("Content-Range = %q, want %q", got, want)
	}

	rest := get(t, s, id, map[string]string{"Range": fmt.Sprintf("bytes=%d-", cut)})
	if rest.Code != http.StatusPartialContent {
		t.Fatalf("resume range = %d, want 206", rest.Code)
	}
	if got, want := rest.Header().Get("Content-Range"), fmt.Sprintf("bytes %d-%d/%d", cut, len(data)-1, len(data)); got != want {
		t.Errorf("resume Content-Range = %q, want %q", got, want)
	}
	if got := rest.Header().Get("X-Checksum-SHA256"); got != sha256Hex(data) {
		t.Errorf("206 X-Checksum-SHA256 = %q, want full-file hash", got)
	}

	stitched := append(first.Body.Bytes(), rest.Body.Bytes()...)
	if !bytes.Equal(stitched, data) {
		t.Error("stitched ranges differ from uploaded bytes")
	}

	beyond := get(t, s, id, map[string]string{"Range": fmt.Sprintf("bytes=%d-", len(data))})
	if beyond.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("range beyond EOF = %d, want 416", beyond.Code)
	}
	if got, want := beyond.Header().Get("Content-Range"), fmt.Sprintf("bytes */%d", len(data)); got != want {
		t.Errorf("416 Content-Range = %q, want %q", got, want)
	}
}

func TestDownloadRangeVariants(t *testing.T) {
	s := newTestServer(t)
	data := randomBytes(t, 1000)
	id := uploadFile(t, s, "variants.bin", data)

	tests := []struct {
		name       string
		header     string
		wantStatus int
		wantBody   []byte
	}{
		{"suffix", "bytes=-100", http.StatusPartialContent, data[900:]},
		{"oversized suffix", "bytes=-4000", http.StatusPartialContent, data},
		{"end clamped to EOF", "bytes=990-5000", http.StatusPartialContent, data[990:]},
		{"single byte", "bytes=0-0", http.StatusPartialContent, data[:1]},
		{"empty suffix", "bytes=-0", http.StatusRequestedRangeNotSatisfiable, nil},
		{"other unit ignored", "chapters=1-2", http.StatusOK, data},
		{"multiple ranges ignored", "bytes=0-1,5-6", http.StatusOK, data},
		{"malformed ignored", "bytes=abc-", http.StatusOK, data},
		{"reversed ignored", "bytes=500-100", http.StatusOK, data},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := get(t, s, id, map[string]string{"Range": tc.header})
			if rec.Code != tc.wantStatus {
				t.Fatalf("Range %q = %d (%s), want %d", tc.header, rec.Code, rec.Body, tc.wantStatus)
			}
			if tc.wantBody != nil && !bytes.Equal(rec.Body.Bytes(), tc.wantBody) {
				t.Errorf("Range %q body = %d bytes, want %d matching bytes", tc.header, rec.Body.Len(), len(tc.wantBody))
			}
		})
	}
}

// Conformance scenario 06: ack is hash-gated — wrong hash keeps the file,
// right hash deletes it, repeat is 404.
func TestAckSemantics(t *testing.T) {
	s := newTestServer(t)
	data := randomBytes(t, 4<<10)
	sum := sha256Hex(data)
	id := uploadFile(t, s, "acked.bin", data)

	if rec := ack(t, s, id, bogusSHA); rec.Code != http.StatusConflict {
		t.Fatalf("wrong-hash ack = %d, want 409", rec.Code)
	}
	if _, ok := findFile(t, s, id); !ok {
		t.Fatal("file must survive a bad ack")
	}
	if rec := get(t, s, id, nil); rec.Code != http.StatusOK {
		t.Errorf("download after bad ack = %d, want 200", rec.Code)
	}

	if rec := ack(t, s, id, sum); rec.Code != http.StatusNoContent {
		t.Fatalf("correct ack = %d (%s), want 204", rec.Code, rec.Body)
	}
	if rec := ack(t, s, id, sum); rec.Code != http.StatusNotFound {
		t.Errorf("second ack = %d, want 404", rec.Code)
	}
	if rec := get(t, s, id, nil); rec.Code != http.StatusNotFound {
		t.Errorf("download after ack = %d, want 404", rec.Code)
	}
	if _, ok := findFile(t, s, id); ok {
		t.Error("acked file still listed")
	}
}

// The ack contract has no 400: a body that cannot yield the stored hash is a
// mismatch, and the file is kept.
func TestAckMalformedBodyKeepsFile(t *testing.T) {
	s := newTestServer(t)
	data := randomBytes(t, 512)
	id := uploadFile(t, s, "kept.bin", data)

	for _, body := range []string{"", "not json", `{"sha256":"short"}`, `{}`} {
		rec := request(t, s, http.MethodPost, prefix+"/files/"+id+"/ack", []byte(body), nil)
		if rec.Code != http.StatusConflict {
			t.Errorf("ack body %q = %d, want 409", body, rec.Code)
		}
	}
	if _, ok := findFile(t, s, id); !ok {
		t.Error("file deleted by a malformed ack")
	}
}

func TestManualDelete(t *testing.T) {
	s := newTestServer(t)
	data := randomBytes(t, 1024)
	id := uploadFile(t, s, "doomed.bin", data)

	if rec := request(t, s, http.MethodDelete, prefix+"/files/"+id, nil, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d, want 204", rec.Code)
	}
	if rec := request(t, s, http.MethodDelete, prefix+"/files/"+id, nil, nil); rec.Code != http.StatusNotFound {
		t.Errorf("second delete = %d, want 404", rec.Code)
	}
	if rec := get(t, s, id, nil); rec.Code != http.StatusNotFound {
		t.Errorf("download after delete = %d, want 404", rec.Code)
	}
	if _, ok := findFile(t, s, id); ok {
		t.Error("deleted file still listed")
	}
}

// Until live relay (C6), a still-uploading id is downloadable nowhere on
// /files/{id}: no download, no ack, no manual delete.
func TestFileEndpointsIgnoreUploadingSession(t *testing.T) {
	s := newTestServer(t)
	data := randomBytes(t, 2048)
	id := createSession(t, s, "open.bin", len(data), sha256Hex(data))

	if rec := get(t, s, id, nil); rec.Code != http.StatusNotFound {
		t.Errorf("download uploading = %d, want 404", rec.Code)
	}
	if rec := ack(t, s, id, sha256Hex(data)); rec.Code != http.StatusNotFound {
		t.Errorf("ack uploading = %d, want 404", rec.Code)
	}
	if rec := request(t, s, http.MethodDelete, prefix+"/files/"+id, nil, nil); rec.Code != http.StatusNotFound {
		t.Errorf("delete uploading = %d, want 404", rec.Code)
	}
	if _, ok := findFile(t, s, id); !ok {
		t.Error("session vanished after refused /files/{id} operations")
	}
}
