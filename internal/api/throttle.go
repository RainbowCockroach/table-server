package api

import (
	"context"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// authThrottle delays repeated 401s per source address to blunt key guessing
// (DESIGN §2 Security): the nth consecutive failure waits base × 2^(n-1),
// capped at max. A correct key clears the source, so a mistyped key costs a
// fraction of a second and a guessing loop costs the cap per attempt.
type authThrottle struct {
	base, max time.Duration

	mu      sync.Mutex
	sources map[string]*authFailures
}

type authFailures struct {
	count int
	last  time.Time
}

const (
	// maxThrottleSources bounds the table: an attacker rotating source
	// addresses must not be able to grow it without limit.
	maxThrottleSources = 4096
	// throttleForget is the idle gap after which a source starts over. Long
	// enough that a paused guessing loop gains nothing, short enough that the
	// table drains on its own.
	throttleForget = 15 * time.Minute
)

// newAuthThrottle returns a throttle, or nil when base is zero — the disabled
// form, which every method tolerates.
func newAuthThrottle(base, max time.Duration) *authThrottle {
	if base <= 0 {
		return nil
	}
	return &authThrottle{base: base, max: max, sources: make(map[string]*authFailures)}
}

// punish blocks for this source's current penalty before its 401 is written,
// returning early if the client hangs up.
func (t *authThrottle) punish(ctx context.Context, source string) {
	if t == nil {
		return
	}
	delay := t.record(source)
	if delay <= 0 {
		return
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

// forgive clears a source that has just authenticated successfully.
func (t *authThrottle) forgive(source string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.sources, source)
}

func (t *authThrottle) record(source string) time.Duration {
	now := time.Now()

	t.mu.Lock()
	defer t.mu.Unlock()

	e := t.sources[source]
	if e == nil {
		if len(t.sources) >= maxThrottleSources {
			t.prune(now)
		}
		if len(t.sources) >= maxThrottleSources {
			// Full of active sources: throttle at the cap rather than evict a
			// counter someone else's attack is accumulating.
			return t.max
		}
		e = &authFailures{}
		t.sources[source] = e
	}
	if now.Sub(e.last) > throttleForget {
		e.count = 0
	}
	e.count++
	e.last = now
	return t.delayFor(e.count)
}

func (t *authThrottle) prune(now time.Time) {
	for source, e := range t.sources {
		if now.Sub(e.last) > throttleForget {
			delete(t.sources, source)
		}
	}
}

func (t *authThrottle) delayFor(failures int) time.Duration {
	d := t.base
	for i := 1; i < failures && d < t.max; i++ {
		d *= 2
	}
	return min(d, t.max)
}

// throttleSource identifies the client for throttling. The documented
// deployment puts Caddy on loopback in front of this server, so a loopback
// peer's last X-Forwarded-For entry — the one that proxy appended — is the
// real client; from any other peer the header is attacker-controlled and
// ignored.
func throttleSource(r *http.Request) string {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}
	if ip := net.ParseIP(peer); ip == nil || !ip.IsLoopback() {
		return peer
	}
	forwarded := r.Header.Get("X-Forwarded-For")
	if i := strings.LastIndex(forwarded, ","); i >= 0 {
		forwarded = forwarded[i+1:]
	}
	if last := strings.TrimSpace(forwarded); last != "" {
		return last
	}
	return peer
}
