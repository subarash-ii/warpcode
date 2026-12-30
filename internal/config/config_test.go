package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// isolate gives the test its own home directory and removes any WARPCODE_*
// variables inherited from the environment so loads are deterministic.
func isolate(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if ok && strings.HasPrefix(key, "WARPCODE_") {
			t.Setenv(key, value) // register restoration
			require.NoError(t, os.Unsetenv(key))
		}
	}
	return home
}

func writeConfig(t *testing.T, dir, content string) string {
	t.Helper()
	path := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestLoadDefaults(t *testing.T) {
	isolate(t)

	cfg, err := Load(Flags{})
	require.NoError(t, err)

	want := &Config{
		Proxy: ProxyConfig{
			ListenAddr:   "127.0.0.1:41987",
			DrainTimeout: 30 * time.Second,
		},
		Warp: WarpConfig{
			Impl:         "warp-pool",
			PoolSize:     1,
			VerifyEgress: true,
			VerifyURL:    "https://[2606:4700:4700::1111]/cdn-cgi/trace",
		},
		OpenCode: OpenCodeConfig{
			LogPath: "",
			DBPath:  "",
			LogPatterns: []string{
				"FreeUsageLimitError",
				"Free usage limit reached",
				"QuotaExceeded",
				"rate_limit_exceeded",
			},
			DBPollInterval: 30 * time.Second,
		},
		Watcher: WatcherConfig{DedupWindow: 60 * time.Second},
		Rotator: RotatorConfig{
			MinInterval: 10 * time.Minute,
			MaxPerHour:  6,
			Backoff:     []time.Duration{2 * time.Second, 8 * time.Second, 32 * time.Second},
		},
		Control: ControlConfig{SocketPath: ""},
		Logging: LoggingConfig{Level: "info", Format: "text", File: ""},
	}
	require.Equal(t, want, cfg)
}

func TestLoadFile(t *testing.T) {
	home := isolate(t)
	path := writeConfig(t, home, `
[proxy]
listen_addr = "127.0.0.1:5555"
drain_timeout = "45s"

[warp]
impl = "cloudflare-warp"
pool_size = 2
verify_egress = false
verify_url = "https://example.com/trace"

[opencode]
log_path = "/tmp/oc.log"
db_path = "/tmp/oc.db"
log_patterns = ["AlphaError", "BetaError"]
db_poll_interval = "5s"

[watcher]
dedup_window = "2m"

[rotator]
min_interval = "1m"
max_per_hour = 3
backoff = ["1s", "4s"]

[control]
socket_path = "/tmp/wc.sock"

[logging]
level = "debug"
format = "json"
file = "/tmp/wc.log"
`)

	cfg, err := Load(Flags{ConfigPath: path})
	require.NoError(t, err)

	require.Equal(t, "127.0.0.1:5555", cfg.Proxy.ListenAddr)
	require.Equal(t, 45*time.Second, cfg.Proxy.DrainTimeout)
	require.Equal(t, "cloudflare-warp", cfg.Warp.Impl)
	require.Equal(t, 2, cfg.Warp.PoolSize)
	require.False(t, cfg.Warp.VerifyEgress)
	require.Equal(t, "https://example.com/trace", cfg.Warp.VerifyURL)
	require.Equal(t, "/tmp/oc.log", cfg.OpenCode.LogPath)
	require.Equal(t, "/tmp/oc.db", cfg.OpenCode.DBPath)
	require.Equal(t, []string{"AlphaError", "BetaError"}, cfg.OpenCode.LogPatterns)
	require.Equal(t, 5*time.Second, cfg.OpenCode.DBPollInterval)
	require.Equal(t, 2*time.Minute, cfg.Watcher.DedupWindow)
	require.Equal(t, time.Minute, cfg.Rotator.MinInterval)
	require.Equal(t, 3, cfg.Rotator.MaxPerHour)
	require.Equal(t, []time.Duration{time.Second, 4 * time.Second}, cfg.Rotator.Backoff)
	require.Equal(t, "/tmp/wc.sock", cfg.Control.SocketPath)
	require.Equal(t, "debug", cfg.Logging.Level)
	require.Equal(t, "json", cfg.Logging.Format)
	require.Equal(t, "/tmp/wc.log", cfg.Logging.File)
}

func TestLoadDefaultConfigLocation(t *testing.T) {
	home := isolate(t)
	dir := filepath.Join(home, ".config", "warpcode")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	writeConfig(t, dir, "[logging]\nlevel = \"warn\"\n")

	cfg, err := Load(Flags{})
	require.NoError(t, err)
	require.Equal(t, "warn", cfg.Logging.Level)
}

func TestPrecedenceFlagsOverEnvOverFile(t *testing.T) {
	home := isolate(t)
	path := writeConfig(t, home, "[logging]\nlevel = \"warn\"\nformat = \"json\"\n")

	cfg, err := Load(Flags{ConfigPath: path})
	require.NoError(t, err)
	require.Equal(t, "warn", cfg.Logging.Level)
	require.Equal(t, "json", cfg.Logging.Format)

	t.Setenv("WARPCODE_LOGGING_LEVEL", "debug")

	cfg, err = Load(Flags{ConfigPath: path})
	require.NoError(t, err)
	require.Equal(t, "debug", cfg.Logging.Level)
	require.Equal(t, "json", cfg.Logging.Format)

	cfg, err = Load(Flags{
		ConfigPath: path,
		Overrides:  map[string]string{"logging.level": "error"},
	})
	require.NoError(t, err)
	require.Equal(t, "error", cfg.Logging.Level)
	require.Equal(t, "json", cfg.Logging.Format)
}

func TestConfigPathFromEnv(t *testing.T) {
	home := isolate(t)
	path := writeConfig(t, home, "[logging]\nlevel = \"error\"\n")
	t.Setenv("WARPCODE_CONFIG", path)

	cfg, err := Load(Flags{})
	require.NoError(t, err)
	require.Equal(t, "error", cfg.Logging.Level)

	cfg, err = Load(Flags{ConfigPath: writeConfig(t, t.TempDir(), "[logging]\nlevel = \"debug\"\n")})
	require.NoError(t, err)
	require.Equal(t, "debug", cfg.Logging.Level)
}

func TestEnvOverrides(t *testing.T) {
	isolate(t)
	t.Setenv("WARPCODE_PROXY_LISTEN_ADDR", "127.0.0.1:12345")
	t.Setenv("WARPCODE_PROXY_DRAIN_TIMEOUT", "1m")
	t.Setenv("WARPCODE_WARP_POOL_SIZE", "4")
	t.Setenv("WARPCODE_WARP_VERIFY_EGRESS", "false")
	t.Setenv("WARPCODE_OPENCODE_LOG_PATTERNS", "AlphaError, BetaError")
	t.Setenv("WARPCODE_ROTATOR_BACKOFF", "1s, 5s")
	t.Setenv("WARPCODE_ROTATOR_MAX_PER_HOUR", "2")
	t.Setenv("WARPCODE_LOGGING_FORMAT", "json")

	cfg, err := Load(Flags{})
	require.NoError(t, err)

	require.Equal(t, "127.0.0.1:12345", cfg.Proxy.ListenAddr)
	require.Equal(t, time.Minute, cfg.Proxy.DrainTimeout)
	require.Equal(t, 4, cfg.Warp.PoolSize)
	require.False(t, cfg.Warp.VerifyEgress)
	require.Equal(t, []string{"AlphaError", "BetaError"}, cfg.OpenCode.LogPatterns)
	require.Equal(t, []time.Duration{time.Second, 5 * time.Second}, cfg.Rotator.Backoff)
	require.Equal(t, 2, cfg.Rotator.MaxPerHour)
	require.Equal(t, "json", cfg.Logging.Format)
	require.Equal(t, "info", cfg.Logging.Level)
}

func TestUnknownTOMLKeyFailsLoad(t *testing.T) {
	home := isolate(t)
	path := writeConfig(t, home, "[proxy]\nlisten_addr = \"127.0.0.1:1234\"\nbogus = true\n")

	cfg, err := Load(Flags{ConfigPath: path})
	require.Error(t, err)
	require.Nil(t, cfg)
	require.Contains(t, err.Error(), "proxy.bogus")
}

func TestInvalidEnumsReportAllFields(t *testing.T) {
	home := isolate(t)
	path := writeConfig(t, home, `
[warp]
impl = "nope"

[logging]
level = "verbose"
format = "xml"
`)

	cfg, err := Load(Flags{ConfigPath: path})
	require.Error(t, err)
	require.Nil(t, cfg)
	require.Contains(t, err.Error(), "warp.impl")
	require.Contains(t, err.Error(), "logging.level")
	require.Contains(t, err.Error(), "logging.format")
}

func TestInvalidValuesReportedTogether(t *testing.T) {
	home := isolate(t)
	path := writeConfig(t, home, `
[proxy]
drain_timeout = "soon"

[warp]
pool_size = 0
verify_url = "://not-a-url"

[opencode]
db_poll_interval = "0s"

[rotator]
max_per_hour = 0
backoff = ["1s", "nope"]
`)

	cfg, err := Load(Flags{ConfigPath: path})
	require.Error(t, err)
	require.Nil(t, cfg)
	for _, field := range []string{
		"proxy.drain_timeout",
		"warp.pool_size",
		"warp.verify_url",
		"opencode.db_poll_interval",
		"rotator.max_per_hour",
		"rotator.backoff",
	} {
		require.Contains(t, err.Error(), field)
	}
}

func TestInvalidEnvValuesReportedTogether(t *testing.T) {
	isolate(t)
	t.Setenv("WARPCODE_WARP_POOL_SIZE", "lots")
	t.Setenv("WARPCODE_LOGGING_LEVEL", "verbose")

	cfg, err := Load(Flags{})
	require.Error(t, err)
	require.Nil(t, cfg)
	require.Contains(t, err.Error(), "warp.pool_size")
	require.Contains(t, err.Error(), "logging.level")
}

func TestMissingExplicitConfigFileFails(t *testing.T) {
	isolate(t)

	cfg, err := Load(Flags{ConfigPath: filepath.Join(t.TempDir(), "missing.toml")})
	require.Error(t, err)
	require.Nil(t, cfg)
}

func TestUnknownOverrideKeyFails(t *testing.T) {
	isolate(t)

	cfg, err := Load(Flags{Overrides: map[string]string{"proxy.nope": "x"}})
	require.Error(t, err)
	require.Nil(t, cfg)
	require.Contains(t, err.Error(), "proxy.nope")
}
