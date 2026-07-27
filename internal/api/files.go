package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/RainbowCockroach/table-server/internal/store"
)

// handleDownload streams a file, honoring single byte ranges so an interrupted
// download resumes instead of restarting (conformance rule 5). A still-uploading
// id is served as a live relay: the full declared Content-Length up front, the
// stream tail-following the writer (DESIGN §2).
func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	d, err := s.store.OpenDownload(r.Context(), r.PathValue("id"))
	switch {
	case errors.Is(err, store.ErrGone):
		writeError(w, http.StatusGone, "file is deleted")
		return
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "no such file")
		return
	case err != nil:
		s.log.Error("open download", "id", r.PathValue("id"), "error", err)
		writeError(w, http.StatusInternalServerError, "could not open file")
		return
	}
	defer func() {
		if err := d.Close(); err != nil {
			s.log.Error("release download", "id", d.File.ID, "error", err)
		}
	}()
	f := d.File

	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("X-Checksum-SHA256", f.SHA256)
	w.Header().Set("Content-Disposition",
		mime.FormatMediaType("attachment", map[string]string{"filename": f.Name}))
	w.Header().Set("Content-Type", "application/octet-stream")

	rng, partial, err := parseRange(r.Header.Get("Range"), f.Size)
	if err == nil && partial && rng.start >= d.Committed() {
		err = errRangeUncommitted
	}
	if err != nil {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", f.Size))
		writeError(w, http.StatusRequestedRangeNotSatisfiable, err.Error())
		return
	}

	status := http.StatusOK
	if partial {
		status = http.StatusPartialContent
		w.Header().Set("Content-Range",
			fmt.Sprintf("bytes %d-%d/%d", rng.start, rng.start+rng.length-1, f.Size))
	}
	w.Header().Set("Content-Length", strconv.FormatInt(rng.length, 10))
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}

	body := d.Reader(r.Context(), rng.start)
	out := io.Writer(w)
	if d.Live() {
		// Headers and every chunk go out now: a live relay must respond
		// immediately and serve at the writer's pace, not the response
		// buffer's (DESIGN §2).
		rc := http.NewResponseController(w)
		_ = rc.Flush()
		out = &flushWriter{w: w, rc: rc}
	}
	if drop, armed := s.dropAfter(r); armed && drop < rng.length {
		if _, err := io.CopyN(out, body, drop); err != nil {
			s.log.Warn("download interrupted", "id", f.ID, "error", err)
			return
		}
		s.log.Info("test fault: dropping download connection", "id", f.ID, "after_bytes", drop)
		abortDownload(w)
	}
	if _, err := io.CopyN(out, body, rng.length); err != nil {
		// Client gone, uploader stalled, or session aborted; the status is
		// already committed, so the cut connection is the answer — the client
		// resumes with Range and deletion stays gated on its ack.
		s.log.Warn("download interrupted", "id", f.ID, "error", err)
	}
}

// flushWriter forwards every chunk to the client as it is written. net/http's
// output buffer would otherwise hold the tail of a live stream while the
// reader waits at the committed frontier.
type flushWriter struct {
	w  io.Writer
	rc *http.ResponseController
}

func (f *flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if n > 0 {
		_ = f.rc.Flush() // a dead client surfaces on the next write
	}
	return n, err
}

// byteRange is the slice of the file a download request asked for.
type byteRange struct {
	start, length int64
}

var (
	errRangeUnsatisfiable = errors.New("range starts beyond the end of the file")
	errRangeUncommitted   = errors.New("range starts beyond the committed bytes")
)

// parseRange interprets a Range header against the file size. partial reports
// whether a range was honored; anything this server does not support — other
// units, multiple ranges, malformed values — is ignored in favor of the full
// file, as RFC 9110 permits. Only a syntactically valid range starting past
// the last byte is an error (416, per the contract).
func parseRange(header string, size int64) (rng byteRange, partial bool, err error) {
	full := byteRange{start: 0, length: size}
	spec, ok := strings.CutPrefix(header, "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return full, false, nil
	}
	first, last, ok := strings.Cut(spec, "-")
	if !ok {
		return full, false, nil
	}

	if first == "" { // suffix form: the last n bytes
		n, err := strconv.ParseInt(last, 10, 64)
		if err != nil {
			return full, false, nil
		}
		if n == 0 {
			return byteRange{}, false, errRangeUnsatisfiable
		}
		n = min(n, size)
		return byteRange{start: size - n, length: n}, true, nil
	}

	start, err := strconv.ParseInt(first, 10, 64)
	if err != nil {
		return full, false, nil
	}
	if start >= size {
		return byteRange{}, false, errRangeUnsatisfiable
	}
	if last == "" {
		return byteRange{start: start, length: size - start}, true, nil
	}
	end, err := strconv.ParseInt(last, 10, 64)
	if err != nil || end < start {
		return full, false, nil
	}
	end = min(end, size-1)
	return byteRange{start: start, length: end - start + 1}, true, nil
}

// maxAckBody bounds the JSON of POST /files/{id}/ack.
const maxAckBody = 4 << 10

// handleAck is the only download-triggered deletion path, and it is gated on
// the client's locally computed hash (DESIGN §1) — "the stream ended" can
// never delete a file.
func (s *Server) handleAck(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	f, err := s.store.Get(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && f.State != store.Available) {
		writeError(w, http.StatusNotFound, "no such file")
		return
	}
	if err != nil {
		s.log.Error("ack lookup", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "could not read file")
		return
	}

	// The contract defines no 400 here: a body that does not yield the stored
	// hash — malformed included — is a mismatch, and the file is kept.
	var req struct {
		SHA256 string `json:"sha256"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAckBody)).Decode(&req); err != nil ||
		req.SHA256 != f.SHA256 {
		writeError(w, http.StatusConflict, "acked hash does not match the stored file")
		return
	}

	switch err := s.store.Remove(r.Context(), id); {
	case errors.Is(err, store.ErrNotFound):
		// Another device's ack or delete won the race; gone is the desired
		// end state (conformance rule 9).
		writeError(w, http.StatusNotFound, "no such file")
	case err != nil:
		s.log.Error("ack delete", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "could not delete file")
	default:
		s.log.Info("file acked and deleted", "id", id, "name", f.Name)
		w.WriteHeader(http.StatusNoContent)
	}
}

// handleDeleteFile is the manual, no-download delete. Still-uploading ids are
// 404 — a session is aborted via DELETE /uploads/{id}.
func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	switch err := s.store.Remove(r.Context(), id); {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "no such file")
	case err != nil:
		s.log.Error("delete file", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "could not delete file")
	default:
		s.log.Info("file deleted", "id", id)
		w.WriteHeader(http.StatusNoContent)
	}
}
