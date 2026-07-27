package api

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

const bogusSHA = "0000000000000000000000000000000000000000000000000000000000000000"

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func request(t *testing.T, s *Server, method, path string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testKey)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func createSession(t *testing.T, s *Server, name string, size int, sum string) string {
	t.Helper()
	body := fmt.Sprintf(`{"name":%q,"size":%d,"sha256":%q}`, name, size, sum)
	rec := request(t, s, http.MethodPost, prefix+"/uploads", []byte(body), nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create session = %d (%s), want 201", rec.Code, rec.Body)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("create response %q: %v", rec.Body, err)
	}
	if created.ID == "" {
		t.Fatalf("create response %q has no id", rec.Body)
	}
	return created.ID
}

func patch(t *testing.T, s *Server, id string, offset int, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	return request(t, s, http.MethodPatch, prefix+"/uploads/"+id, body, map[string]string{
		"Upload-Offset": strconv.Itoa(offset),
		"Content-Type":  "application/offset+octet-stream",
	})
}

func listFiles(t *testing.T, s *Server) []fileView {
	t.Helper()
	rec := do(t, s, http.MethodGet, prefix+"/files", testKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d, want 200", rec.Code)
	}
	var files []fileView
	if err := json.Unmarshal(rec.Body.Bytes(), &files); err != nil {
		t.Fatalf("listing %q: %v", rec.Body, err)
	}
	return files
}

func findFile(t *testing.T, s *Server, id string) (fileView, bool) {
	t.Helper()
	for _, f := range listFiles(t, s) {
		if f.ID == id {
			return f, true
		}
	}
	return fileView{}, false
}

// A whole file in one PATCH finalizes it and starts the TTL.
func TestUploadSinglePatchFinalizes(t *testing.T) {
	s := newTestServer(t)
	data := randomBytes(t, 64<<10)
	sum := sha256Hex(data)

	id := createSession(t, s, "single.bin", len(data), sum)

	if f, ok := findFile(t, s, id); !ok {
		t.Fatal("session not listed while uploading")
	} else if f.State != "uploading" || f.BytesReceived != 0 || f.ExpiresAt != nil || f.UploadedAt != nil {
		t.Errorf("uploading entry = %+v, want state uploading, 0 bytes, null timestamps", f)
	}

	rec := patch(t, s, id, 0, data)
	if rec.Code != http.StatusOK {
		t.Fatalf("finalizing PATCH = %d (%s), want 200", rec.Code, rec.Body)
	}

	var f fileView
	if err := json.Unmarshal(rec.Body.Bytes(), &f); err != nil {
		t.Fatalf("finalize response %q: %v", rec.Body, err)
	}
	if f.State != "available" || f.BytesReceived != int64(len(data)) || f.SHA256 != sum {
		t.Errorf("finalized file = %+v, want available with %d bytes and hash %s", f, len(data), sum)
	}
	if f.UploadedAt == nil || f.ExpiresAt == nil {
		t.Errorf("finalized file = %+v, want non-null uploaded_at and expires_at", f)
	}

	// The session is gone even though the file remains.
	if rec := request(t, s, http.MethodHead, prefix+"/uploads/"+id, nil, nil); rec.Code != http.StatusNotFound {
		t.Errorf("HEAD after finalize = %d, want 404", rec.Code)
	}
}

// Conformance rule 2: resume from the server's committed offset, and a stale
// offset is refused with 409 carrying that offset.
func TestUploadResumeFromCommittedOffset(t *testing.T) {
	s := newTestServer(t)
	data := randomBytes(t, 32<<10)
	sum := sha256Hex(data)
	half := len(data) / 2

	id := createSession(t, s, "resume.bin", len(data), sum)

	rec := patch(t, s, id, 0, data[:half])
	if rec.Code != http.StatusNoContent {
		t.Fatalf("first half = %d (%s), want 204", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Upload-Offset"); got != strconv.Itoa(half) {
		t.Errorf("Upload-Offset after first half = %q, want %d", got, half)
	}

	rec = request(t, s, http.MethodHead, prefix+"/uploads/"+id, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Upload-Offset"); got != strconv.Itoa(half) {
		t.Errorf("HEAD Upload-Offset = %q, want %d", got, half)
	}

	rec = patch(t, s, id, 0, data[:half])
	if rec.Code != http.StatusConflict {
		t.Errorf("replay from zero = %d, want 409", rec.Code)
	}
	if got := rec.Header().Get("Upload-Offset"); got != strconv.Itoa(half) {
		t.Errorf("409 Upload-Offset = %q, want %d", got, half)
	}

	if f, ok := findFile(t, s, id); !ok || f.BytesReceived != int64(half) {
		t.Errorf("uploading progress = %+v, want bytes_received %d", f, half)
	}

	if rec := patch(t, s, id, half, data[half:]); rec.Code != http.StatusOK {
		t.Fatalf("second half = %d (%s), want 200", rec.Code, rec.Body)
	}
}

// A missing or unparseable Upload-Offset takes the same 409 path, which tells
// the client where to resume.
func TestUploadOffsetHeaderMalformed(t *testing.T) {
	s := newTestServer(t)
	data := randomBytes(t, 1024)
	id := createSession(t, s, "hdr.bin", len(data), sha256Hex(data))

	for _, offset := range []string{"", "abc", "-1"} {
		headers := map[string]string{}
		if offset != "" {
			headers["Upload-Offset"] = offset
		}
		rec := request(t, s, http.MethodPatch, prefix+"/uploads/"+id, data, headers)
		if rec.Code != http.StatusConflict {
			t.Errorf("Upload-Offset %q = %d, want 409", offset, rec.Code)
		}
		if got := rec.Header().Get("Upload-Offset"); got != "0" {
			t.Errorf("Upload-Offset %q: response offset = %q, want 0", offset, got)
		}
	}
}

// Conformance scenario 04: a corrupt upload is rejected at finalize, the
// session is destroyed, and the file never becomes visible.
func TestUploadHashMismatchDestroysSession(t *testing.T) {
	s := newTestServer(t)
	data := randomBytes(t, 8<<10)

	id := createSession(t, s, "liar.bin", len(data), bogusSHA)

	if rec := patch(t, s, id, 0, data); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("finalize with wrong declared hash = %d (%s), want 422", rec.Code, rec.Body)
	}
	if rec := request(t, s, http.MethodHead, prefix+"/uploads/"+id, nil, nil); rec.Code != http.StatusNotFound {
		t.Errorf("HEAD after rejection = %d, want 404", rec.Code)
	}
	if f, ok := findFile(t, s, id); ok {
		t.Errorf("rejected upload is listed: %+v", f)
	}
}

// A body longer than the declared size is a finalize failure, not a truncation.
func TestUploadExcessBytesRejected(t *testing.T) {
	s := newTestServer(t)
	data := randomBytes(t, 4<<10)
	id := createSession(t, s, "toolong.bin", len(data), sha256Hex(data))

	if rec := patch(t, s, id, 0, append(data, 'x')); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("oversized body = %d, want 422", rec.Code)
	}
	if _, ok := findFile(t, s, id); ok {
		t.Error("session survived an oversized body")
	}
}

func TestAbortUpload(t *testing.T) {
	s := newTestServer(t)
	data := randomBytes(t, 2048)
	id := createSession(t, s, "abort.bin", len(data), sha256Hex(data))

	if rec := patch(t, s, id, 0, data[:100]); rec.Code != http.StatusNoContent {
		t.Fatalf("partial PATCH = %d, want 204", rec.Code)
	}
	if rec := request(t, s, http.MethodDelete, prefix+"/uploads/"+id, nil, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("abort = %d, want 204", rec.Code)
	}
	if rec := request(t, s, http.MethodDelete, prefix+"/uploads/"+id, nil, nil); rec.Code != http.StatusNotFound {
		t.Errorf("second abort = %d, want 404", rec.Code)
	}
	if _, ok := findFile(t, s, id); ok {
		t.Error("aborted session is still listed")
	}
}

func TestCreateUploadValidation(t *testing.T) {
	s := newTestServer(t)
	valid := sha256Hex([]byte("x"))

	tests := []struct {
		name string
		body string
		want int
	}{
		{"empty name", fmt.Sprintf(`{"name":"","size":1,"sha256":%q}`, valid), http.StatusBadRequest},
		{"control character in name", fmt.Sprintf(`{"name":"a\nb","size":1,"sha256":%q}`, valid), http.StatusBadRequest},
		{"zero size", fmt.Sprintf(`{"name":"a","size":0,"sha256":%q}`, valid), http.StatusBadRequest},
		{"negative size", fmt.Sprintf(`{"name":"a","size":-5,"sha256":%q}`, valid), http.StatusBadRequest},
		{"short hash", `{"name":"a","size":1,"sha256":"abc"}`, http.StatusBadRequest},
		{"uppercase hash", fmt.Sprintf(`{"name":"a","size":1,"sha256":%q}`, "AB"+valid[2:]), http.StatusBadRequest},
		{"not json", `nope`, http.StatusBadRequest},
		{"over max size", fmt.Sprintf(`{"name":"a","size":%d,"sha256":%q}`, testMaxSize+1, valid), http.StatusRequestEntityTooLarge},
		{"at max size", fmt.Sprintf(`{"name":"a","size":%d,"sha256":%q}`, testMaxSize, valid), http.StatusCreated},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := request(t, s, http.MethodPost, prefix+"/uploads", []byte(tc.body), nil)
			if rec.Code != tc.want {
				t.Errorf("status = %d (%s), want %d", rec.Code, rec.Body, tc.want)
			}
		})
	}
}

func TestUnknownSession(t *testing.T) {
	s := newTestServer(t)
	const id = "11111111-2222-4333-8444-555555555555"

	if rec := request(t, s, http.MethodHead, prefix+"/uploads/"+id, nil, nil); rec.Code != http.StatusNotFound {
		t.Errorf("HEAD unknown = %d, want 404", rec.Code)
	}
	if rec := patch(t, s, id, 0, []byte("x")); rec.Code != http.StatusNotFound {
		t.Errorf("PATCH unknown = %d, want 404", rec.Code)
	}
	if rec := request(t, s, http.MethodDelete, prefix+"/uploads/"+id, nil, nil); rec.Code != http.StatusNotFound {
		t.Errorf("DELETE unknown = %d, want 404", rec.Code)
	}
}
