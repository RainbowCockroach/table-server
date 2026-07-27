package api

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// newFaultServer runs the API over a real socket: the abrupt close is
// connection-level behavior a ResponseRecorder cannot carry.
func newFaultServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	s := newTestServer(t)
	s.cfg.TestFaults = true
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	return s, ts
}

// Conformance scenario 10, download half: the server sends exactly n flushed
// bytes, no clean EOF, and the standard Range resume (rule 5) recovers.
func TestFaultDownloadDrop(t *testing.T) {
	s, ts := newFaultServer(t)
	data := randomBytes(t, 64<<10)
	id := uploadFile(t, s, "drop_dl.bin", data)
	const drop = 20000

	req, err := http.NewRequest(http.MethodGet, ts.URL+prefix+"/files/"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testKey)
	req.Header.Set(dropAfterHeader, strconv.Itoa(drop))

	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("request failed before the body: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if resp.ContentLength != int64(len(data)) {
		t.Errorf("Content-Length = %d, want the full size %d", resp.ContentLength, len(data))
	}

	part, readErr := io.ReadAll(resp.Body)
	if readErr == nil {
		t.Fatal("body ended with a clean EOF, want an abrupt close")
	}
	if len(part) != drop {
		t.Fatalf("received %d bytes before the drop, want exactly %d", len(part), drop)
	}
	if !bytes.Equal(part, data[:drop]) {
		t.Error("bytes before the drop differ from the file")
	}

	rest := get(t, s, id, map[string]string{"Range": fmt.Sprintf("bytes=%d-", drop)})
	if rest.Code != http.StatusPartialContent {
		t.Fatalf("Range resume = %d, want 206", rest.Code)
	}
	if stitched := append(part, rest.Body.Bytes()...); !bytes.Equal(stitched, data) {
		t.Error("stitched download differs from uploaded bytes")
	}
}

// Conformance scenario 10, upload half: the server commits exactly n request
// bytes before closing, HEAD reports that offset, and resume finalizes.
func TestFaultUploadDrop(t *testing.T) {
	s, ts := newFaultServer(t)
	data := randomBytes(t, 64<<10)
	sum := sha256Hex(data)
	id := createSession(t, s, "drop_ul.bin", len(data), sum)
	const drop = 20000

	req, err := http.NewRequest(http.MethodPatch, ts.URL+prefix+"/uploads/"+id, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testKey)
	req.Header.Set("Upload-Offset", "0")
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	req.Header.Set(dropAfterHeader, strconv.Itoa(drop))

	if resp, err := ts.Client().Do(req); err == nil {
		resp.Body.Close()
		t.Fatalf("PATCH answered %d, want an abrupt close", resp.StatusCode)
	}

	rec := request(t, s, http.MethodHead, prefix+"/uploads/"+id, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD after drop = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Upload-Offset"); got != strconv.Itoa(drop) {
		t.Fatalf("committed offset after drop = %q, want %d", got, drop)
	}

	if rec := patch(t, s, id, drop, data[drop:]); rec.Code != http.StatusOK {
		t.Fatalf("resume after drop = %d (%s), want 200 finalize", rec.Code, rec.Body)
	}
	dl := get(t, s, id, nil)
	if dl.Code != http.StatusOK || sha256Hex(dl.Body.Bytes()) != sum {
		t.Errorf("fault-recovered upload: download = %d, hash match = %v",
			dl.Code, sha256Hex(dl.Body.Bytes()) == sum)
	}
}

// With TABLE_TEST_FAULTS off — the default — the header is ignored entirely.
func TestFaultHeaderIgnoredWhenDisabled(t *testing.T) {
	s := newTestServer(t)
	data := randomBytes(t, 8<<10)
	sum := sha256Hex(data)

	id := createSession(t, s, "ignored_ul.bin", len(data), sum)
	rec := request(t, s, http.MethodPatch, prefix+"/uploads/"+id, data, map[string]string{
		"Upload-Offset": "0",
		"Content-Type":  "application/offset+octet-stream",
		dropAfterHeader: "100",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH with ignored fault header = %d (%s), want 200 finalize", rec.Code, rec.Body)
	}

	dl := get(t, s, id, map[string]string{dropAfterHeader: "100"})
	if dl.Code != http.StatusOK {
		t.Fatalf("GET with ignored fault header = %d, want 200", dl.Code)
	}
	if !bytes.Equal(dl.Body.Bytes(), data) {
		t.Error("download with ignored fault header is not the full file")
	}
}

// A malformed value never arms the fault, even with faults enabled.
func TestFaultHeaderMalformedIgnored(t *testing.T) {
	s, _ := newFaultServer(t)
	data := randomBytes(t, 4<<10)
	id := uploadFile(t, s, "malformed.bin", data)

	for _, v := range []string{"abc", "-1", ""} {
		dl := get(t, s, id, map[string]string{dropAfterHeader: v})
		if dl.Code != http.StatusOK || !bytes.Equal(dl.Body.Bytes(), data) {
			t.Errorf("fault header %q: status = %d, full body = %v — want a normal 200",
				v, dl.Code, bytes.Equal(dl.Body.Bytes(), data))
		}
	}
}
