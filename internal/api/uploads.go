package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/RainbowCockroach/table-server/internal/store"
)

// maxCreateBody bounds the JSON of POST /uploads; the file bytes never come
// through this path.
const maxCreateBody = 4 << 10

type uploadCreate struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// handleCreateUpload opens a session from the declared name, size, and hash
// (conformance rule 1). The TTL does not start here.
func (s *Server) handleCreateUpload(w http.ResponseWriter, r *http.Request) {
	var req uploadCreate
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCreateBody)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "body must be JSON: {name, size, sha256}")
		return
	}

	switch {
	case !validName(req.Name):
		writeError(w, http.StatusBadRequest, "name must be 1-255 bytes and contain no control characters")
		return
	case req.Size < 1:
		writeError(w, http.StatusBadRequest, "size must be a positive integer")
		return
	case !validSHA256(req.SHA256):
		writeError(w, http.StatusBadRequest, "sha256 must be 64 lowercase hex characters")
		return
	case req.Size > s.cfg.MaxFileSize:
		writeError(w, http.StatusRequestEntityTooLarge,
			"size exceeds the server maximum of "+strconv.FormatInt(s.cfg.MaxFileSize, 10)+" bytes")
		return
	}

	f, err := s.store.CreateUpload(r.Context(), req.Name, req.Size, req.SHA256)
	if err != nil {
		s.log.Error("create upload session", "error", err)
		writeError(w, http.StatusInternalServerError, "could not create upload session")
		return
	}
	s.log.Info("upload session created", "id", f.ID, "name", f.Name, "size", f.Size)
	writeJSON(w, http.StatusCreated, map[string]string{"id": f.ID})
}

// handleUploadOffset answers HEAD /uploads/{id} with the committed offset —
// the only offset a client may resume from (conformance rule 2).
func (s *Server) handleUploadOffset(w http.ResponseWriter, r *http.Request) {
	f, err := s.store.Session(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeSessionLookupError(w, err)
		return
	}
	setUploadOffset(w, f.BytesReceived)
	w.WriteHeader(http.StatusOK)
}

// handleAppendUpload streams the request body into the session at the client's
// declared offset, finalizing when the last byte lands.
func (s *Server) handleAppendUpload(w http.ResponseWriter, r *http.Request) {
	body := io.Reader(r.Body)
	drop, dropArmed := s.dropAfter(r)
	if dropArmed {
		body = io.LimitReader(r.Body, drop)
	}

	f, err := s.store.Append(r.Context(), r.PathValue("id"), requestedOffset(r), body)

	// The abort waits for Append so the dropped bytes are committed first:
	// HEAD must report exactly `drop` afterwards (DESIGN §2 fault injection).
	if dropArmed {
		s.log.Info("test fault: dropping upload connection", "id", r.PathValue("id"), "after_bytes", drop)
		abortUpload()
	}

	var mismatch *store.OffsetMismatchError
	var verify *store.VerifyError
	switch {
	case errors.As(err, &mismatch):
		setUploadOffset(w, mismatch.Committed)
		writeError(w, http.StatusConflict, mismatch.Error())
	case errors.As(err, &verify):
		s.log.Warn("upload rejected at finalize", "id", r.PathValue("id"), "reason", verify.Reason)
		writeError(w, http.StatusUnprocessableEntity, verify.Error())
	case errors.Is(err, store.ErrNotFound):
		s.writeSessionLookupError(w, err)
	case err != nil:
		// Usually the client vanished mid-body; the offset it can resume from
		// is already committed, so there is nothing to repair here.
		s.log.Warn("upload interrupted", "id", r.PathValue("id"), "error", err)
		writeError(w, http.StatusInternalServerError, "could not append to upload session")
	case f.State == store.Available:
		s.log.Info("upload finalized", "id", f.ID, "name", f.Name, "size", f.Size, "expires_at", f.ExpiresAt)
		writeJSON(w, http.StatusOK, newFileView(f))
	default:
		setUploadOffset(w, f.BytesReceived)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) handleAbortUpload(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.store.AbortUpload(r.Context(), id); err != nil {
		s.writeSessionLookupError(w, err)
		return
	}
	s.log.Info("upload session aborted", "id", id)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) writeSessionLookupError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no such upload session")
		return
	}
	s.log.Error("upload session lookup", "error", err)
	writeError(w, http.StatusInternalServerError, "could not read upload session")
}

// requestedOffset reads Upload-Offset. A missing or malformed header yields -1,
// which no committed offset can equal, so it takes the contract's 409 path —
// the only PATCH response that tells the client where to resume.
func requestedOffset(r *http.Request) int64 {
	n, err := strconv.ParseInt(r.Header.Get("Upload-Offset"), 10, 64)
	if err != nil || n < 0 {
		return -1
	}
	return n
}

func setUploadOffset(w http.ResponseWriter, offset int64) {
	w.Header().Set("Upload-Offset", strconv.FormatInt(offset, 10))
}

// validName keeps the declared filename printable: it is echoed back in
// Content-Disposition, and is never used as a storage path.
func validName(name string) bool {
	if len(name) < 1 || len(name) > 255 {
		return false
	}
	return strings.IndexFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) < 0
}

func validSHA256(sum string) bool {
	if len(sum) != 64 {
		return false
	}
	for _, c := range sum {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
