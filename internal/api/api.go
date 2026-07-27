// Package api is the HTTP layer: routing, the bearer-key gate, and the
// handlers behind /api/v1. The wire contract it implements is openapi.yaml —
// that file is authoritative for status codes, headers, and schemas.
package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
)

const prefix = "/api/v1"

// Config is the subset of server configuration the HTTP layer needs.
type Config struct {
	APIKey string
}

// Server routes and serves the API.
type Server struct {
	cfg     Config
	log     *slog.Logger
	handler http.Handler
}

func New(cfg Config, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{cfg: cfg, log: logger}

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+prefix+"/files", s.handleListFiles)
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
// listed. Empty until the store exists, but always an array, never null.
func (s *Server) handleListFiles(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, []fileView{})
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

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// Status is already committed; an encode failure means the client is gone.
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
