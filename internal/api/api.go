// Package api is the HTTP layer: routing, the bearer-key gate, and the
// handlers behind /api/v1. The wire contract it implements is openapi.yaml —
// that file is authoritative for status codes, headers, and schemas.
package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/RainbowCockroach/table-server/internal/store"
)

const prefix = "/api/v1"

// Config is the subset of server configuration the HTTP layer needs.
type Config struct {
	APIKey      string
	MaxFileSize int64
	// AuthThrottleBase is the delay on a source's first failed authentication,
	// doubling per consecutive failure up to AuthThrottleMax. Zero disables
	// the throttle.
	AuthThrottleBase time.Duration
	AuthThrottleMax  time.Duration
	// TestFaults arms X-Test-Drop-After (DESIGN §2) — never in production.
	TestFaults bool
}

// Server routes and serves the API.
type Server struct {
	cfg      Config
	store    *store.Store
	log      *slog.Logger
	throttle *authThrottle
	handler  http.Handler
}

func New(cfg Config, st *store.Store, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		cfg:      cfg,
		store:    st,
		log:      logger,
		throttle: newAuthThrottle(cfg.AuthThrottleBase, cfg.AuthThrottleMax),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST "+prefix+"/uploads", s.handleCreateUpload)
	mux.HandleFunc("HEAD "+prefix+"/uploads/{id}", s.handleUploadOffset)
	mux.HandleFunc("PATCH "+prefix+"/uploads/{id}", s.handleAppendUpload)
	mux.HandleFunc("DELETE "+prefix+"/uploads/{id}", s.handleAbortUpload)
	mux.HandleFunc("GET "+prefix+"/files", s.handleListFiles)
	mux.HandleFunc("GET "+prefix+"/files/{id}", s.handleDownload)
	mux.HandleFunc("DELETE "+prefix+"/files/{id}", s.handleDeleteFile)
	mux.HandleFunc("POST "+prefix+"/files/{id}/ack", s.handleAck)
	// Unknown paths answer in the contract's error shape, not net/http's plain text.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "no such endpoint")
	})

	// Auth wraps the whole mux, so unknown paths 401 before 404 and an
	// unauthenticated caller learns nothing about what exists.
	s.handler = s.requireAuth(mux)
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

// handleListFiles lists available and uploading files; deleting ones are never
// listed. Always an array, never null.
func (s *Server) handleListFiles(w http.ResponseWriter, r *http.Request) {
	files, err := s.store.List(r.Context())
	if err != nil {
		s.log.Error("list files", "error", err)
		writeError(w, http.StatusInternalServerError, "could not list files")
		return
	}

	views := make([]fileView, 0, len(files))
	for _, f := range files {
		views = append(views, newFileView(f))
	}
	writeJSON(w, http.StatusOK, views)
}

// fileView is the File schema from openapi.yaml.
type fileView struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	Size          int64   `json:"size"`
	SHA256        string  `json:"sha256"`
	State         string  `json:"state"`
	BytesReceived int64   `json:"bytes_received"`
	UploadedAt    *string `json:"uploaded_at"`
	ExpiresAt     *string `json:"expires_at"`
}

func newFileView(f store.File) fileView {
	return fileView{
		ID:            f.ID,
		Name:          f.Name,
		Size:          f.Size,
		SHA256:        f.SHA256,
		State:         string(f.State),
		BytesReceived: f.BytesReceived,
		UploadedAt:    timestamp(f.UploadedAt),
		ExpiresAt:     timestamp(f.ExpiresAt),
	}
}

// timestamp renders a time as RFC 3339, or null while the upload is unfinished
// — an uploading file has no finalize time and no TTL yet.
func timestamp(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339Nano)
	return &s
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// Status is already committed; an encode failure means the client is gone.
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
