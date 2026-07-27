package main

import (
	"testing"
	"time"
)

func TestLoadConfigDefaults(t *testing.T) {
	t.Setenv("TABLE_API_KEY", "devkey")

	cfg, err := loadConfig(nil)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if cfg.apiKey != "devkey" {
		t.Errorf("apiKey = %q, want devkey", cfg.apiKey)
	}
	if cfg.dataDir != defaultDataDir {
		t.Errorf("dataDir = %q, want %q", cfg.dataDir, defaultDataDir)
	}
	if cfg.addr != defaultAddr {
		t.Errorf("addr = %q, want %q", cfg.addr, defaultAddr)
	}
	if cfg.maxFileSize != 10<<30 {
		t.Errorf("maxFileSize = %d, want %d", cfg.maxFileSize, int64(10)<<30)
	}
	if cfg.ttl != 10*time.Minute {
		t.Errorf("ttl = %s, want 10m", cfg.ttl)
	}
	if cfg.sweepInterval != 15*time.Second {
		t.Errorf("sweepInterval = %s, want 15s", cfg.sweepInterval)
	}
	if cfg.stallTimeout != 60*time.Second {
		t.Errorf("stallTimeout = %s, want 60s", cfg.stallTimeout)
	}
	if cfg.uploadIdleTimeout != time.Hour {
		t.Errorf("uploadIdleTimeout = %s, want 1h", cfg.uploadIdleTimeout)
	}
	if cfg.authThrottleBase != 250*time.Millisecond || cfg.authThrottleMax != 15*time.Second {
		t.Errorf("authThrottle = %s..%s, want 250ms..15s", cfg.authThrottleBase, cfg.authThrottleMax)
	}
	if cfg.testFaults {
		t.Error("testFaults must default to off")
	}
}

func TestLoadConfigFromEnv(t *testing.T) {
	t.Setenv("TABLE_API_KEY", "envkey")
	t.Setenv("TABLE_DATA_DIR", "/data/table")
	t.Setenv("TABLE_ADDR", "0.0.0.0:9000")
	t.Setenv("TABLE_MAX_FILE_SIZE", "512MiB")
	t.Setenv("TABLE_TTL", "5s")
	t.Setenv("TABLE_SWEEP_INTERVAL", "2s")
	t.Setenv("TABLE_STALL_TIMEOUT", "10s")
	t.Setenv("TABLE_UPLOAD_IDLE_TIMEOUT", "90s")
	t.Setenv("TABLE_AUTH_THROTTLE_BASE", "0s")
	t.Setenv("TABLE_AUTH_THROTTLE_MAX", "1s")
	t.Setenv("TABLE_TEST_FAULTS", "1")

	cfg, err := loadConfig(nil)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if cfg.dataDir != "/data/table" || cfg.addr != "0.0.0.0:9000" {
		t.Errorf("dataDir/addr = %q/%q", cfg.dataDir, cfg.addr)
	}
	if cfg.maxFileSize != 512<<20 {
		t.Errorf("maxFileSize = %d, want %d", cfg.maxFileSize, int64(512)<<20)
	}
	if cfg.ttl != 5*time.Second {
		t.Errorf("ttl = %s, want 5s", cfg.ttl)
	}
	if cfg.sweepInterval != 2*time.Second {
		t.Errorf("sweepInterval = %s, want 2s", cfg.sweepInterval)
	}
	if cfg.stallTimeout != 10*time.Second {
		t.Errorf("stallTimeout = %s, want 10s", cfg.stallTimeout)
	}
	if cfg.uploadIdleTimeout != 90*time.Second {
		t.Errorf("uploadIdleTimeout = %s, want 90s", cfg.uploadIdleTimeout)
	}
	// A zero base is the documented way to switch the 401 throttle off.
	if cfg.authThrottleBase != 0 || cfg.authThrottleMax != time.Second {
		t.Errorf("authThrottle = %s..%s, want 0s..1s", cfg.authThrottleBase, cfg.authThrottleMax)
	}
	if !cfg.testFaults {
		t.Error("testFaults = false, want true for TABLE_TEST_FAULTS=1")
	}
}

func TestFlagsOverrideEnv(t *testing.T) {
	t.Setenv("TABLE_API_KEY", "envkey")
	t.Setenv("TABLE_TTL", "5s")

	cfg, err := loadConfig([]string{"-api-key", "flagkey", "-ttl", "30s"})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.apiKey != "flagkey" {
		t.Errorf("apiKey = %q, want flagkey", cfg.apiKey)
	}
	if cfg.ttl != 30*time.Second {
		t.Errorf("ttl = %s, want 30s", cfg.ttl)
	}
}

func TestLoadConfigRejectsBadInput(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
	}{
		{"missing api key", map[string]string{"TABLE_API_KEY": ""}},
		{"bad size", map[string]string{"TABLE_API_KEY": "k", "TABLE_MAX_FILE_SIZE": "lots"}},
		{"zero size", map[string]string{"TABLE_API_KEY": "k", "TABLE_MAX_FILE_SIZE": "0"}},
		{"bad ttl", map[string]string{"TABLE_API_KEY": "k", "TABLE_TTL": "soon"}},
		{"zero ttl", map[string]string{"TABLE_API_KEY": "k", "TABLE_TTL": "0s"}},
		{"bad sweep interval", map[string]string{"TABLE_API_KEY": "k", "TABLE_SWEEP_INTERVAL": "often"}},
		{"zero sweep interval", map[string]string{"TABLE_API_KEY": "k", "TABLE_SWEEP_INTERVAL": "0s"}},
		{"bad stall timeout", map[string]string{"TABLE_API_KEY": "k", "TABLE_STALL_TIMEOUT": "later"}},
		{"zero stall timeout", map[string]string{"TABLE_API_KEY": "k", "TABLE_STALL_TIMEOUT": "0s"}},
		{"bad upload idle timeout", map[string]string{"TABLE_API_KEY": "k", "TABLE_UPLOAD_IDLE_TIMEOUT": "eventually"}},
		{"zero upload idle timeout", map[string]string{"TABLE_API_KEY": "k", "TABLE_UPLOAD_IDLE_TIMEOUT": "0s"}},
		{"negative throttle base", map[string]string{"TABLE_API_KEY": "k", "TABLE_AUTH_THROTTLE_BASE": "-1s"}},
		{"throttle max below base", map[string]string{"TABLE_API_KEY": "k", "TABLE_AUTH_THROTTLE_BASE": "5s", "TABLE_AUTH_THROTTLE_MAX": "1s"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if _, err := loadConfig(nil); err == nil {
				t.Fatal("expected an error, got nil")
			}
		})
	}
}

// Fault injection must stay off unless explicitly switched on.
func TestParseBool(t *testing.T) {
	on := []string{"1", "true", "TRUE", "yes", "on", " 1 "}
	off := []string{"", "0", "false", "no", "off", "maybe"}

	for _, s := range on {
		if !parseBool(s) {
			t.Errorf("parseBool(%q) = false, want true", s)
		}
	}
	for _, s := range off {
		if parseBool(s) {
			t.Errorf("parseBool(%q) = true, want false", s)
		}
	}
}

func TestParseSize(t *testing.T) {
	ok := map[string]int64{
		"1":      1,
		"1024":   1024,
		"10B":    10,
		"4KiB":   4 << 10,
		"512MiB": 512 << 20,
		"10GiB":  10 << 30,
		"2gb":    2e9,
		"3M":     3 << 20,
	}
	for in, want := range ok {
		got, err := parseSize(in)
		if err != nil {
			t.Errorf("parseSize(%q): %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("parseSize(%q) = %d, want %d", in, got, want)
		}
	}

	for _, in := range []string{"", "  ", "-1", "0", "abc", "1.5GiB", "GiB", "9223372036854775807GiB"} {
		if got, err := parseSize(in); err == nil {
			t.Errorf("parseSize(%q) = %d, want an error", in, got)
		}
	}
}
