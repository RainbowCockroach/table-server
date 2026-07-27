package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"
)

// requireAuth gates every request on the shared key. Failure is a bare 401
// with no body — the contract is explicit about that.
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		source := throttleSource(r)
		if !s.authorized(r) {
			s.log.Warn("auth rejected", "source", source, "method", r.Method, "path", r.URL.Path)
			s.throttle.punish(r.Context(), source)
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		s.throttle.forgive(source)
		next.ServeHTTP(w, r)
	})
}

// authorized compares digests rather than the raw strings so the comparison is
// length-independent: ConstantTimeCompare short-circuits on unequal lengths,
// which would leak the key's length.
func (s *Server) authorized(r *http.Request) bool {
	const scheme = "Bearer "
	header := r.Header.Get("Authorization")
	if len(header) < len(scheme) || !strings.EqualFold(header[:len(scheme)], scheme) {
		return false
	}
	presented := sha256.Sum256([]byte(header[len(scheme):]))
	expected := sha256.Sum256([]byte(s.cfg.APIKey))
	return subtle.ConstantTimeCompare(presented[:], expected[:]) == 1
}
