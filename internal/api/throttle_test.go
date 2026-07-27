package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/RainbowCockroach/table-server/internal/store"
)

func TestThrottleDelayDoublesAndCaps(t *testing.T) {
	tr := newAuthThrottle(100*time.Millisecond, 400*time.Millisecond)

	want := []time.Duration{100, 200, 400, 400, 400}
	for i, ms := range want {
		if got := tr.record("10.0.0.1"); got != ms*time.Millisecond {
			t.Errorf("failure %d delay = %s, want %s", i+1, got, ms*time.Millisecond)
		}
	}
	// Failures are counted per source, not globally.
	if got := tr.record("10.0.0.2"); got != 100*time.Millisecond {
		t.Errorf("first failure from a second source = %s, want 100ms", got)
	}
}

func TestThrottleForgivesAfterSuccessAndIdleGap(t *testing.T) {
	tr := newAuthThrottle(100*time.Millisecond, time.Second)

	tr.record("10.0.0.1")
	tr.record("10.0.0.1")
	tr.forgive("10.0.0.1")
	if got := tr.record("10.0.0.1"); got != 100*time.Millisecond {
		t.Errorf("delay after a successful auth = %s, want the base 100ms", got)
	}

	tr.sources["10.0.0.1"].last = time.Now().Add(-throttleForget - time.Minute)
	if got := tr.record("10.0.0.1"); got != 100*time.Millisecond {
		t.Errorf("delay after the idle gap = %s, want the base 100ms", got)
	}
}

// The table must not grow without bound; sources past the cap still pay.
func TestThrottleBoundsTable(t *testing.T) {
	tr := newAuthThrottle(time.Millisecond, time.Second)

	stale := time.Now().Add(-throttleForget - time.Minute)
	for i := range maxThrottleSources {
		source := string(rune(i))
		tr.record(source)
		if i%2 == 0 {
			tr.sources[source].last = stale
		}
	}

	if got := tr.record("fresh-source"); got != time.Millisecond {
		t.Errorf("delay after pruning = %s, want the base 1ms", got)
	}
	if len(tr.sources) > maxThrottleSources {
		t.Errorf("table holds %d sources, want at most %d", len(tr.sources), maxThrottleSources)
	}

	for i := len(tr.sources); i < maxThrottleSources; i++ {
		tr.record("filler" + string(rune(i)))
	}
	if got := tr.record("overflow"); got != time.Second {
		t.Errorf("delay from a full table = %s, want the cap 1s", got)
	}
	if _, recorded := tr.sources["overflow"]; recorded {
		t.Error("a full table must not record new sources")
	}
}

func TestThrottleDisabledAndNilSafe(t *testing.T) {
	if tr := newAuthThrottle(0, time.Second); tr != nil {
		t.Fatalf("zero base = %v, want a disabled (nil) throttle", tr)
	}
	var tr *authThrottle
	start := time.Now()
	tr.punish(context.Background(), "10.0.0.1")
	tr.forgive("10.0.0.1")
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("disabled throttle delayed by %s", elapsed)
	}
}

// A client that hangs up must not tie up its goroutine for the whole penalty.
func TestThrottlePunishStopsOnCancel(t *testing.T) {
	tr := newAuthThrottle(time.Minute, time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	tr.punish(ctx, "10.0.0.1")
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("punish waited %s after the client hung up", elapsed)
	}
}

func TestThrottleSource(t *testing.T) {
	tests := []struct {
		name       string
		remoteAddr string
		forwarded  string
		want       string
	}{
		{"direct peer", "203.0.113.7:5000", "", "203.0.113.7"},
		{"direct peer ignores forwarded header", "203.0.113.7:5000", "198.51.100.9", "203.0.113.7"},
		{"behind local proxy", "127.0.0.1:5000", "198.51.100.9", "198.51.100.9"},
		{"spoofed prefix behind local proxy", "127.0.0.1:5000", "1.2.3.4, 198.51.100.9", "198.51.100.9"},
		{"local proxy without header", "127.0.0.1:5000", "", "127.0.0.1"},
		{"local proxy with blank header", "127.0.0.1:5000", "   ", "127.0.0.1"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, prefix+"/files", nil)
			r.RemoteAddr = tc.remoteAddr
			if tc.forwarded != "" {
				r.Header.Set("X-Forwarded-For", tc.forwarded)
			}
			if got := throttleSource(r); got != tc.want {
				t.Errorf("throttleSource = %q, want %q", got, tc.want)
			}
		})
	}
}

// End to end: the throttle only ever delays 401s, and a correct key clears it.
func TestAuthThrottleAppliesToFailuresOnly(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir, store.Config{TTL: testTTL, StallTimeout: testStall, UploadIdleTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := New(Config{
		APIKey:           testKey,
		MaxFileSize:      testMaxSize,
		AuthThrottleBase: 40 * time.Millisecond,
		AuthThrottleMax:  time.Second,
	}, st, slog.New(slog.DiscardHandler))

	start := time.Now()
	for range 3 {
		if rec := do(t, s, http.MethodGet, prefix+"/files", "wrong"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	}
	// 40 + 80 + 160ms, minus scheduling slack.
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
		t.Errorf("three failed attempts took %s, want the growing penalty", elapsed)
	}

	start = time.Now()
	if rec := do(t, s, http.MethodGet, prefix+"/files", testKey); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if elapsed := time.Since(start); elapsed > 40*time.Millisecond {
		t.Errorf("authenticated request waited %s; the throttle must not touch it", elapsed)
	}
	if got := s.throttle.record(throttleSourceOf(t)); got != 40*time.Millisecond {
		t.Errorf("delay after a successful auth = %s, want the base 40ms", got)
	}
}

// throttleSourceOf is the source string httptest requests are attributed to.
func throttleSourceOf(t *testing.T) string {
	t.Helper()
	return throttleSource(httptest.NewRequest(http.MethodGet, prefix+"/files", nil))
}
