// Package config loads, validates, and exposes warpcode configuration.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Config is the fully resolved and validated warpcode configuration.
type Config struct {
	Proxy    ProxyConfig
	Warp     WarpConfig
	OpenCode OpenCodeConfig
	Watcher  WatcherConfig
	Rotator  RotatorConfig
	Control  ControlConfig
	Logging  LoggingConfig
}

// ProxyConfig configures the local forward proxy listener.
type ProxyConfig struct {
	ListenAddr   string
	DrainTimeout time.Duration
}

// WarpConfig configures the Cloudflare WARP tunnel pool.
type WarpConfig struct {
	Impl         string
	PoolSize     int
	VerifyEgress bool
	VerifyURL    string
}

// OpenCodeConfig configures observation of OpenCode's artifacts.
type OpenCodeConfig struct {
	LogPath        string
	DBPath         string
	LogPatterns    []string
	DBPollInterval time.Duration
}

// WatcherConfig configures watcher-wide behavior.
type WatcherConfig struct {
	DedupWindow time.Duration
}

// RotatorConfig configures tunnel rotation and its safety rails.
type RotatorConfig struct {
	MinInterval time.Duration
	MaxPerHour  int
	Backoff     []time.Duration
}

// ControlConfig configures the local control socket.
type ControlConfig struct {
	SocketPath string
}

// LoggingConfig configures structured logging.
type LoggingConfig struct {
	Level  string
	Format string
	File   string
}

// Flags holds CLI-level inputs to Load.
type Flags struct {
	// ConfigPath is an explicit path to the TOML config file. When empty,
	// WARPCODE_CONFIG is consulted and then the default location.
	ConfigPath string
	// Overrides maps dotted config keys (for example "logging.level") to
	// string values supplied on the command line. Values use the same
	// syntax as environment variables.
	Overrides map[string]string
}

// Defaults returns the compiled default configuration from
// ARCHITECTURE.md §8.
func Defaults() Config {
	return Config{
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
		Watcher: WatcherConfig{
			DedupWindow: 60 * time.Second,
		},
		Rotator: RotatorConfig{
			MinInterval: 10 * time.Minute,
			MaxPerHour:  6,
			Backoff:     []time.Duration{2 * time.Second, 8 * time.Second, 32 * time.Second},
		},
		Control: ControlConfig{
			SocketPath: "",
		},
		Logging: LoggingConfig{
			Level:  "info",
			Format: "text",
			File:   "",
		},
	}
}

// configKeys lists every supported dotted configuration key. It drives
// environment variable lookup and override validation.
var configKeys = []string{
	"proxy.listen_addr",
	"proxy.drain_timeout",
	"warp.impl",
	"warp.pool_size",
	"warp.verify_egress",
	"warp.verify_url",
	"opencode.log_path",
	"opencode.db_path",
	"opencode.log_patterns",
	"opencode.db_poll_interval",
	"watcher.dedup_window",
	"rotator.min_interval",
	"rotator.max_per_hour",
	"rotator.backoff",
	"control.socket_path",
	"logging.level",
	"logging.format",
	"logging.file",
}

// Load resolves configuration in order: CLI flags, environment variables
// (WARPCODE_*), the TOML config file, and compiled defaults. It returns an
// error listing every invalid field rather than stopping at the first.
func Load(flags Flags) (*Config, error) {
	cfg := Defaults()
	var errs []error

	path, explicit := resolveConfigPath(flags)
	if path != "" {
		data, err := os.ReadFile(path)
		switch {
		case err == nil:
			applyFile(&cfg, data, &errs)
		case errors.Is(err, os.ErrNotExist) && !explicit:
			// Config file is optional; defaults apply.
		case errors.Is(err, os.ErrNotExist):
			return nil, fmt.Errorf("config file %s does not exist", path)
		default:
			return nil, fmt.Errorf("read config file %s: %w", path, err)
		}
	}

	for _, key := range configKeys {
		envName := "WARPCODE_" + strings.ToUpper(strings.ReplaceAll(key, ".", "_"))
		if value, ok := os.LookupEnv(envName); ok {
			if err := applyString(&cfg, key, value); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", envName, err))
			}
		}
	}

	overrideKeys := make([]string, 0, len(flags.Overrides))
	for key := range flags.Overrides {
		overrideKeys = append(overrideKeys, key)
	}
	sort.Strings(overrideKeys)
	for _, key := range overrideKeys {
		if err := applyString(&cfg, key, flags.Overrides[key]); err != nil {
			errs = append(errs, err)
		}
	}

	errs = append(errs, validate(&cfg)...)
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return &cfg, nil
}

// resolveConfigPath returns the config file path and whether it was chosen
// explicitly (by flag or environment). A missing explicitly chosen file is
// an error; a missing default file is not.
func resolveConfigPath(flags Flags) (string, bool) {
	if flags.ConfigPath != "" {
		return flags.ConfigPath, true
	}
	if p := os.Getenv("WARPCODE_CONFIG"); p != "" {
		return p, true
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", false
	}
	return filepath.Join(home, ".config", "warpcode", "config.toml"), false
}

// File representation uses pointer leaves so that omitted keys do not
// overwrite defaults, and keeps durations as strings so every invalid
// value can be reported in one pass.
type fileConfig struct {
	Proxy    fileProxy    `toml:"proxy"`
	Warp     fileWarp     `toml:"warp"`
	OpenCode fileOpenCode `toml:"opencode"`
	Watcher  fileWatcher  `toml:"watcher"`
	Rotator  fileRotator  `toml:"rotator"`
	Control  fileControl  `toml:"control"`
	Logging  fileLogging  `toml:"logging"`
}

type fileProxy struct {
	ListenAddr   *string `toml:"listen_addr"`
	DrainTimeout *string `toml:"drain_timeout"`
}

type fileWarp struct {
	Impl         *string `toml:"impl"`
	PoolSize     *int    `toml:"pool_size"`
	VerifyEgress *bool   `toml:"verify_egress"`
	VerifyURL    *string `toml:"verify_url"`
}

type fileOpenCode struct {
	LogPath        *string   `toml:"log_path"`
	DBPath         *string   `toml:"db_path"`
	LogPatterns    *[]string `toml:"log_patterns"`
	DBPollInterval *string   `toml:"db_poll_interval"`
}

type fileWatcher struct {
	DedupWindow *string `toml:"dedup_window"`
}

type fileRotator struct {
	MinInterval *string   `toml:"min_interval"`
	MaxPerHour  *int      `toml:"max_per_hour"`
	Backoff     *[]string `toml:"backoff"`
}

type fileControl struct {
	SocketPath *string `toml:"socket_path"`
}

type fileLogging struct {
	Level  *string `toml:"level"`
	Format *string `toml:"format"`
	File   *string `toml:"file"`
}

func applyFile(cfg *Config, data []byte, errs *[]error) {
	var raw fileConfig
	md, err := toml.Decode(string(data), &raw)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("parse config file: %w", err))
		return
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, key := range undecoded {
			keys[i] = key.String()
		}
		*errs = append(*errs, fmt.Errorf("unknown config keys: %s", strings.Join(keys, ", ")))
	}

	if raw.Proxy.ListenAddr != nil {
		cfg.Proxy.ListenAddr = *raw.Proxy.ListenAddr
	}
	if raw.Proxy.DrainTimeout != nil {
		applyDuration(&cfg.Proxy.DrainTimeout, "proxy.drain_timeout", *raw.Proxy.DrainTimeout, errs)
	}

	if raw.Warp.Impl != nil {
		cfg.Warp.Impl = *raw.Warp.Impl
	}
	if raw.Warp.PoolSize != nil {
		cfg.Warp.PoolSize = *raw.Warp.PoolSize
	}
	if raw.Warp.VerifyEgress != nil {
		cfg.Warp.VerifyEgress = *raw.Warp.VerifyEgress
	}
	if raw.Warp.VerifyURL != nil {
		cfg.Warp.VerifyURL = *raw.Warp.VerifyURL
	}

	if raw.OpenCode.LogPath != nil {
		cfg.OpenCode.LogPath = *raw.OpenCode.LogPath
	}
	if raw.OpenCode.DBPath != nil {
		cfg.OpenCode.DBPath = *raw.OpenCode.DBPath
	}
	if raw.OpenCode.LogPatterns != nil {
		cfg.OpenCode.LogPatterns = append([]string(nil), (*raw.OpenCode.LogPatterns)...)
	}
	if raw.OpenCode.DBPollInterval != nil {
		applyDuration(&cfg.OpenCode.DBPollInterval, "opencode.db_poll_interval", *raw.OpenCode.DBPollInterval, errs)
	}

	if raw.Watcher.DedupWindow != nil {
		applyDuration(&cfg.Watcher.DedupWindow, "watcher.dedup_window", *raw.Watcher.DedupWindow, errs)
	}

	if raw.Rotator.MinInterval != nil {
		applyDuration(&cfg.Rotator.MinInterval, "rotator.min_interval", *raw.Rotator.MinInterval, errs)
	}
	if raw.Rotator.MaxPerHour != nil {
		cfg.Rotator.MaxPerHour = *raw.Rotator.MaxPerHour
	}
	if raw.Rotator.Backoff != nil {
		applyDurations(&cfg.Rotator.Backoff, "rotator.backoff", *raw.Rotator.Backoff, errs)
	}

	if raw.Control.SocketPath != nil {
		cfg.Control.SocketPath = *raw.Control.SocketPath
	}

	if raw.Logging.Level != nil {
		cfg.Logging.Level = *raw.Logging.Level
	}
	if raw.Logging.Format != nil {
		cfg.Logging.Format = *raw.Logging.Format
	}
	if raw.Logging.File != nil {
		cfg.Logging.File = *raw.Logging.File
	}
}

func applyDuration(dst *time.Duration, field, value string, errs *[]error) {
	d, err := time.ParseDuration(value)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("%s: invalid duration %q: %w", field, value, err))
		return
	}
	*dst = d
}

func applyDurations(dst *[]time.Duration, field string, values []string, errs *[]error) {
	out := make([]time.Duration, 0, len(values))
	for i, value := range values {
		d, err := time.ParseDuration(value)
		if err != nil {
			*errs = append(*errs, fmt.Errorf("%s[%d]: invalid duration %q: %w", field, i, value, err))
			continue
		}
		out = append(out, d)
	}
	*dst = out
}

// applyString applies a single dotted-key value using env/flag syntax.
func applyString(cfg *Config, key, value string) error {
	switch key {
	case "proxy.listen_addr":
		cfg.Proxy.ListenAddr = value
	case "proxy.drain_timeout":
		return setDuration(&cfg.Proxy.DrainTimeout, key, value)
	case "warp.impl":
		cfg.Warp.Impl = value
	case "warp.pool_size":
		n, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("%s: invalid integer %q", key, value)
		}
		cfg.Warp.PoolSize = n
	case "warp.verify_egress":
		b, err := strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("%s: invalid boolean %q", key, value)
		}
		cfg.Warp.VerifyEgress = b
	case "warp.verify_url":
		cfg.Warp.VerifyURL = value
	case "opencode.log_path":
		cfg.OpenCode.LogPath = value
	case "opencode.db_path":
		cfg.OpenCode.DBPath = value
	case "opencode.log_patterns":
		cfg.OpenCode.LogPatterns = splitList(value)
	case "opencode.db_poll_interval":
		return setDuration(&cfg.OpenCode.DBPollInterval, key, value)
	case "watcher.dedup_window":
		return setDuration(&cfg.Watcher.DedupWindow, key, value)
	case "rotator.min_interval":
		return setDuration(&cfg.Rotator.MinInterval, key, value)
	case "rotator.max_per_hour":
		n, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("%s: invalid integer %q", key, value)
		}
		cfg.Rotator.MaxPerHour = n
	case "rotator.backoff":
		var errs []error
		applyDurations(&cfg.Rotator.Backoff, key, splitList(value), &errs)
		return errors.Join(errs...)
	case "control.socket_path":
		cfg.Control.SocketPath = value
	case "logging.level":
		cfg.Logging.Level = value
	case "logging.format":
		cfg.Logging.Format = value
	case "logging.file":
		cfg.Logging.File = value
	default:
		return fmt.Errorf("unknown config key %q", key)
	}
	return nil
}

func setDuration(dst *time.Duration, field, value string) error {
	d, err := time.ParseDuration(value)
	if err != nil {
		return fmt.Errorf("%s: invalid duration %q", field, value)
	}
	*dst = d
	return nil
}

// splitList parses comma-separated environment/flag list values.
func splitList(value string) []string {
	if strings.TrimSpace(value) == "" {
		return []string{}
	}
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// validate collects every invalid field as a separate error.
func validate(cfg *Config) []error {
	var errs []error
	add := func(field, format string, args ...any) {
		errs = append(errs, fmt.Errorf("%s: %s", field, fmt.Sprintf(format, args...)))
	}

	if err := validateListenAddr(cfg.Proxy.ListenAddr); err != nil {
		add("proxy.listen_addr", "%v", err)
	}
	if cfg.Proxy.DrainTimeout <= 0 {
		add("proxy.drain_timeout", "must be greater than 0")
	}

	switch cfg.Warp.Impl {
	case "warp-pool", "cloudflare-warp":
	default:
		add("warp.impl", "must be one of warp-pool, cloudflare-warp (got %q)", cfg.Warp.Impl)
	}
	if cfg.Warp.PoolSize < 1 {
		add("warp.pool_size", "must be at least 1")
	}
	if cfg.Warp.VerifyEgress {
		if err := validateURL(cfg.Warp.VerifyURL); err != nil {
			add("warp.verify_url", "%v", err)
		}
	}

	for i, pattern := range cfg.OpenCode.LogPatterns {
		if _, err := regexp.Compile(pattern); err != nil {
			add(fmt.Sprintf("opencode.log_patterns[%d]", i), "invalid regular expression %q: %v", pattern, err)
		}
	}
	if cfg.OpenCode.DBPollInterval <= 0 {
		add("opencode.db_poll_interval", "must be greater than 0")
	}

	if cfg.Watcher.DedupWindow <= 0 {
		add("watcher.dedup_window", "must be greater than 0")
	}

	if cfg.Rotator.MinInterval < 0 {
		add("rotator.min_interval", "must not be negative")
	}
	if cfg.Rotator.MaxPerHour < 1 {
		add("rotator.max_per_hour", "must be at least 1")
	}
	for i, d := range cfg.Rotator.Backoff {
		if d <= 0 {
			add(fmt.Sprintf("rotator.backoff[%d]", i), "must be greater than 0")
		}
	}

	switch cfg.Logging.Level {
	case "debug", "info", "warn", "error":
	default:
		add("logging.level", "must be one of debug, info, warn, error (got %q)", cfg.Logging.Level)
	}
	switch cfg.Logging.Format {
	case "text", "json":
	default:
		add("logging.format", "must be one of text, json (got %q)", cfg.Logging.Format)
	}

	return errs
}

func validateListenAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid host:port address %q", addr)
	}
	if host == "" {
		return fmt.Errorf("host must not be empty in %q", addr)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("invalid port %q in %q", port, addr)
	}
	return nil
}

func validateURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL %q", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("URL %q must use http or https", raw)
	}
	if u.Host == "" {
		return fmt.Errorf("URL %q must include a host", raw)
	}
	return nil
}
