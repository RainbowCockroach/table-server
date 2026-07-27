package api

import (
	"net/http"
	"strconv"
)

// Test-only fault injection (DESIGN §2): with TABLE_TEST_FAULTS=1, an
// X-Test-Drop-After header forces a deterministic mid-transfer connection
// drop so client test suites can exercise their resume paths.

const dropAfterHeader = "X-Test-Drop-After"

// dropAfter reports whether the request armed a fault, and after how many
// bytes. With faults disabled — the default, and always in production — the
// header is ignored entirely, per the contract. A malformed value is also
// ignored rather than erroring: the header must never be able to change
// production-shaped behavior.
func (s *Server) dropAfter(r *http.Request) (int64, bool) {
	if !s.cfg.TestFaults {
		return 0, false
	}
	n, err := strconv.ParseInt(r.Header.Get(dropAfterHeader), 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// Both aborts panic with http.ErrAbortHandler: the server drops the
// connection with no response terminator and no logged stack trace, and
// deferred cleanups still run on the way out.

// abortDownload flushes the body bytes already written, then kills the
// connection — the client receives exactly those bytes and no clean EOF.
func abortDownload(w http.ResponseWriter) {
	_ = http.NewResponseController(w).Flush()
	panic(http.ErrAbortHandler)
}

// abortUpload kills the connection without touching the response: a Flush
// here would commit a "200 OK" header for the unwritten response, turning
// the drop into a clean empty reply instead of a dead connection.
func abortUpload() {
	panic(http.ErrAbortHandler)
}
