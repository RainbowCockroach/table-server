package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// config holds every tunable. Values come from TABLE_* environment variables;
// flags of the same name override them.
type config struct {
	apiKey            string
	dataDir           string
	addr              string
	maxFileSize       int64
	ttl               time.Duration
	sweepInterval     time.Duration
	stallTimeout      time.Duration
	uploadIdleTimeout time.Duration
	authThrottleBase  time.Duration
	authThrottleMax   time.Duration
	testFaults        bool
}

const (
	defaultDataDir     = "/var/lib/table"
	defaultAddr        = "127.0.0.1:8080"
	defaultMaxFileSize = "10GiB"
	defaultTTL         = "10m"
	// Conformance scenario 07 waits only TTL + 20s for expiry — keep this ≤ 15s.
	defaultSweepInterval     = "15s"
	defaultStallTimeout      = "60s"
	defaultUploadIdleTimeout = "1h"
	defaultAuthThrottleBase  = "250ms"
	defaultAuthThrottleMax   = "15s"
)

// loadConfig parses args (excluding the program name) over the environment.
func loadConfig(args []string) (config, error) {
	fs := flag.NewFlagSet("table-server", flag.ContinueOnError)

	apiKey := fs.String("api-key", env("TABLE_API_KEY", ""), "shared API key (TABLE_API_KEY)")
	dataDir := fs.String("data-dir", env("TABLE_DATA_DIR", defaultDataDir), "data directory (TABLE_DATA_DIR)")
	addr := fs.String("addr", env("TABLE_ADDR", defaultAddr), "listen address (TABLE_ADDR)")
	maxSize := fs.String("max-file-size", env("TABLE_MAX_FILE_SIZE", defaultMaxFileSize), "max declared upload size, e.g. 10GiB (TABLE_MAX_FILE_SIZE)")
	ttl := fs.String("ttl", env("TABLE_TTL", defaultTTL), "time from finalize to expiry, e.g. 10m (TABLE_TTL)")
	sweep := fs.String("sweep-interval", env("TABLE_SWEEP_INTERVAL", defaultSweepInterval), "TTL sweeper cadence, e.g. 15s (TABLE_SWEEP_INTERVAL)")
	stall := fs.String("stall-timeout", env("TABLE_STALL_TIMEOUT", defaultStallTimeout), "live-relay wait for new upload bytes before cutting the stream, e.g. 60s (TABLE_STALL_TIMEOUT)")
	uploadIdle := fs.String("upload-idle-timeout", env("TABLE_UPLOAD_IDLE_TIMEOUT", defaultUploadIdleTimeout), "how long an upload session survives without new bytes, e.g. 1h (TABLE_UPLOAD_IDLE_TIMEOUT)")
	throttleBase := fs.String("auth-throttle-base", env("TABLE_AUTH_THROTTLE_BASE", defaultAuthThrottleBase), "delay on a source's first failed auth, doubling per failure; 0 disables (TABLE_AUTH_THROTTLE_BASE)")
	throttleMax := fs.String("auth-throttle-max", env("TABLE_AUTH_THROTTLE_MAX", defaultAuthThrottleMax), "cap on the failed-auth delay, e.g. 15s (TABLE_AUTH_THROTTLE_MAX)")
	testFaults := fs.String("test-faults", env("TABLE_TEST_FAULTS", ""), "enable X-Test-Drop-After fault injection: 1/true (TABLE_TEST_FAULTS)")

	if err := fs.Parse(args); err != nil {
		return config{}, err
	}

	cfg := config{
		apiKey:     *apiKey,
		dataDir:    *dataDir,
		addr:       *addr,
		testFaults: parseBool(*testFaults),
	}

	if cfg.apiKey == "" {
		return config{}, errors.New("TABLE_API_KEY is required")
	}

	var err error
	if cfg.maxFileSize, err = parseSize(*maxSize); err != nil {
		return config{}, fmt.Errorf("TABLE_MAX_FILE_SIZE: %w", err)
	}

	durations := []struct {
		name     string
		raw      string
		dst      *time.Duration
		zeroOkay bool
	}{
		{"TABLE_TTL", *ttl, &cfg.ttl, false},
		{"TABLE_SWEEP_INTERVAL", *sweep, &cfg.sweepInterval, false},
		{"TABLE_STALL_TIMEOUT", *stall, &cfg.stallTimeout, false},
		{"TABLE_UPLOAD_IDLE_TIMEOUT", *uploadIdle, &cfg.uploadIdleTimeout, false},
		// A zero base switches the 401 throttle off entirely.
		{"TABLE_AUTH_THROTTLE_BASE", *throttleBase, &cfg.authThrottleBase, true},
		{"TABLE_AUTH_THROTTLE_MAX", *throttleMax, &cfg.authThrottleMax, true},
	}
	for _, d := range durations {
		if *d.dst, err = parseDuration(d.raw, d.zeroOkay); err != nil {
			return config{}, fmt.Errorf("%s: %w", d.name, err)
		}
	}
	if cfg.authThrottleMax < cfg.authThrottleBase {
		return config{}, fmt.Errorf("TABLE_AUTH_THROTTLE_MAX: must be at least TABLE_AUTH_THROTTLE_BASE (%s), got %s",
			cfg.authThrottleBase, cfg.authThrottleMax)
	}

	return cfg, nil
}

func parseDuration(s string, zeroOkay bool) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	if d < 0 || (d == 0 && !zeroOkay) {
		return 0, fmt.Errorf("must be positive, got %s", d)
	}
	return d, nil
}

func env(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}

// parseBool accepts only an explicit affirmative, so fault injection can never
// switch itself on by accident.
func parseBool(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

var sizeUnits = []struct {
	suffix string
	factor int64
}{
	{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10},
	{"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3},
	{"G", 1 << 30}, {"M", 1 << 20}, {"K", 1 << 10},
	{"B", 1}, {"", 1},
}

// parseSize accepts a plain byte count or a binary/decimal suffix ("10GiB").
func parseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("empty")
	}
	for _, u := range sizeUnits {
		if !strings.HasSuffix(strings.ToUpper(s), strings.ToUpper(u.suffix)) {
			continue
		}
		digits := strings.TrimSpace(s[:len(s)-len(u.suffix)])
		n, err := strconv.ParseInt(digits, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid size %q", s)
		}
		if n <= 0 {
			return 0, fmt.Errorf("must be positive, got %q", s)
		}
		if n > (1<<62)/u.factor {
			return 0, fmt.Errorf("size %q overflows", s)
		}
		return n * u.factor, nil
	}
	return 0, fmt.Errorf("invalid size %q", s)
}
