// Package config defines the runtime configuration for the workspace MCP
// server and its supervisor.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// TunnelBackend identifies the connectivity mechanism used to expose the MCP
// endpoint externally.
type TunnelBackend string

const (
	// TunnelCloudflared uses a Cloudflare quick tunnel (no account needed).
	TunnelCloudflared TunnelBackend = "cloudflared"
	// TunnelTailscale exposes the endpoint through a tailnet.
	TunnelTailscale TunnelBackend = "tailscale"
	// TunnelNgrok exposes the endpoint through ngrok.
	TunnelNgrok TunnelBackend = "ngrok"
	// TunnelDirect binds a public interface without a tunnel (self-hosted VMs).
	TunnelDirect TunnelBackend = "direct"
	// TunnelNone disables external exposure (local testing only).
	TunnelNone TunnelBackend = "none"
)

// RunnerType describes the kind of runner the workspace runs on.
type RunnerType string

const (
	RunnerHosted          RunnerType = "github-hosted"
	RunnerSelfHosted      RunnerType = "self-hosted-persistent"
	RunnerSelfHostedEphem RunnerType = "self-hosted-ephemeral"
	RunnerDocker          RunnerType = "docker"
	RunnerUnknown         RunnerType = "unknown"
)

// Duration is a time.Duration that marshals to and from a human-readable
// string ("120m", "24h", "500ms"). Bare numbers are read as nanoseconds, which
// is what time.Duration encodes, so configs written before this type existed
// still load.
type Duration time.Duration

// Duration returns the underlying time.Duration.
func (d Duration) Duration() time.Duration { return time.Duration(d) }

// UnmarshalJSON accepts `"120m"` (string) or `7200000000000` (nanoseconds).
func (d *Duration) UnmarshalJSON(b []byte) error {
	data := strings.TrimSpace(string(b))
	if data == "" || data == "null" {
		*d = 0
		return nil
	}
	if data[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		if s == "" {
			*d = 0
			return nil
		}
		v, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("invalid duration %q: %w", s, err)
		}
		*d = Duration(v)
		return nil
	}
	var ns int64
	if err := json.Unmarshal(b, &ns); err != nil {
		return fmt.Errorf("invalid duration %s: want a string like \"30m\" or integer nanoseconds", data)
	}
	*d = Duration(ns)
	return nil
}

// MarshalJSON writes the duration as a string.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// Config is the complete runtime configuration.
type Config struct {
	// Workspace identity
	WorkspaceID   string     `json:"workspace_id"`
	WorkspaceRoot string     `json:"workspace_root"`
	StateDir      string     `json:"state_dir"`
	RunnerID      string     `json:"runner_id"`
	RunnerType    RunnerType `json:"runner_type"`

	// HTTP server
	ListenAddr string `json:"listen_addr"`
	AdminAddr  string `json:"admin_addr"`
	// AuthToken is read from the config file (the workflows put it there) but
	// never serialized: MarshalJSON redacts it, and the type's own MarshalJSON
	// is never used for the whole struct.
	AuthToken      string   `json:"auth_token"`
	SessionTimeout Duration `json:"session_timeout"`
	RequestTimeout Duration `json:"request_timeout"`

	// Filesystem security
	MaxFileSize   int64 `json:"max_file_size"`
	MaxOutputSize int64 `json:"max_output_size"`

	// Terminal
	DefaultTimeout Duration `json:"default_timeout"`
	MaxTimeout     Duration `json:"max_timeout"`
	MaxProcesses   int      `json:"max_processes"`

	// Lifecycle policies
	ExpiresAfter  Duration `json:"expires_after"`
	InactivityTTL Duration `json:"inactivity_timeout"`
	DestroyOnStop bool     `json:"destroy_on_stop"`

	// Connectivity
	Tunnel      TunnelBackend `json:"tunnel"`
	TunnelToken string        `json:"-"` // tailscale/ngrok token; never serialized
	TunnelExtra []string      `json:"tunnel_extra,omitempty"`
	PublicPort  int           `json:"public_port"` // used by the direct backend

	// TunnelCommand overrides the tunnel binary path for the command-based
	// backends (cloudflared/ngrok). Empty means resolve from PATH. It exists
	// so deployments (and tests) can pin or stub the tunnel binary.
	TunnelCommand string `json:"tunnel_command,omitempty"`

	// Supervision
	RestartBackoff    Duration `json:"restart_backoff"`
	RestartMaxBackoff Duration `json:"restart_max_backoff"`
	HealthInterval    Duration `json:"health_interval"`

	// Logging
	LogFile  string `json:"log_file"`
	LogLevel string `json:"log_level"`
}

// Defaults returns a Config populated with safe defaults.
func Defaults() Config {
	return Config{
		WorkspaceID:       randomID(),
		WorkspaceRoot:     "/tmp/github-runner-workspace",
		StateDir:          "/tmp/github-runner-workspace/.workspace",
		RunnerID:          "",
		RunnerType:        RunnerUnknown,
		ListenAddr:        "127.0.0.1:8080",
		AdminAddr:         "127.0.0.1:9100",
		SessionTimeout:    Duration(2 * time.Hour),
		RequestTimeout:    Duration(120 * time.Second),
		MaxFileSize:       10 << 20, // 10 MiB
		MaxOutputSize:     1 << 20,  // 1 MiB per stream
		DefaultTimeout:    Duration(60 * time.Second),
		MaxTimeout:        Duration(30 * time.Minute),
		MaxProcesses:      32,
		ExpiresAfter:      Duration(6 * time.Hour),
		InactivityTTL:     Duration(0), // disabled by default
		Tunnel:            TunnelCloudflared,
		PublicPort:        8080,
		RestartBackoff:    Duration(2 * time.Second),
		RestartMaxBackoff: Duration(1 * time.Minute),
		HealthInterval:    Duration(10 * time.Second),
		LogLevel:          "info",
	}
}

// Validate checks the configuration for consistency and rejects insecure
// combinations (for example an empty auth token).
func (c Config) Validate() error {
	if strings.TrimSpace(c.WorkspaceID) == "" {
		return errors.New("config: workspace_id must not be empty")
	}
	if strings.TrimSpace(c.AuthToken) == "" {
		return errors.New("config: auth token must not be empty")
	}
	if len(c.AuthToken) < 32 {
		return errors.New("config: auth token must be at least 32 characters")
	}
	if c.WorkspaceRoot == "" {
		return errors.New("config: workspace_root must not be empty")
	}
	if !filepath.IsAbs(c.WorkspaceRoot) {
		return fmt.Errorf("config: workspace_root %q must be an absolute path", c.WorkspaceRoot)
	}
	if c.ListenAddr == "" {
		return errors.New("config: listen_addr must not be empty")
	}
	switch c.Tunnel {
	case TunnelCloudflared, TunnelTailscale, TunnelNgrok, TunnelDirect, TunnelNone:
	default:
		return fmt.Errorf("config: unknown tunnel backend %q", c.Tunnel)
	}
	if c.MaxFileSize <= 0 || c.MaxOutputSize <= 0 {
		return errors.New("config: size limits must be positive")
	}
	// Timers must be positive: a zero or negative ticker panics in the
	// supervisor's monitor loop.
	for name, d := range map[string]time.Duration{
		"health_interval":     time.Duration(c.HealthInterval),
		"restart_backoff":     time.Duration(c.RestartBackoff),
		"restart_max_backoff": time.Duration(c.RestartMaxBackoff),
		"session_timeout":     time.Duration(c.SessionTimeout),
		"request_timeout":     time.Duration(c.RequestTimeout),
	} {
		if d <= 0 {
			return fmt.Errorf("config: %s must be positive", name)
		}
	}
	return nil
}

// Load reads a JSON config file (if path is non-empty), applies environment
// overrides (prefix WSMCP_), and returns the validated configuration.
func Load(path string) (Config, error) {
	cfg := Defaults()

	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return cfg, fmt.Errorf("config: read %s: %w", path, err)
		}
		if err := json.Unmarshal(data, &cfg); err != nil {
			return cfg, fmt.Errorf("config: parse %s: %w", path, err)
		}
	}
	applyEnv(&cfg)

	// Token can come from a dedicated file to keep it out of argv/env dumps.
	if tokFile := os.Getenv("WSMCP_AUTH_TOKEN_FILE"); tokFile != "" {
		b, err := os.ReadFile(tokFile)
		if err != nil {
			return cfg, fmt.Errorf("config: read token file: %w", err)
		}
		cfg.AuthToken = strings.TrimSpace(string(b))
	}

	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// MarshalJSON serializes the config with the auth token redacted, so logging
// or dumping a Config can never leak the bearer token.
func (c Config) MarshalJSON() ([]byte, error) {
	type alias Config // avoids recursion into MarshalJSON
	out := alias(c)
	out.AuthToken = ""
	out.TunnelToken = ""
	return json.Marshal(out)
}

// applyEnv overlays WSMCP_* environment variables on the config.
func applyEnv(cfg *Config) {
	if v := os.Getenv("WSMCP_WORKSPACE_ID"); v != "" {
		cfg.WorkspaceID = v
	}
	if v := os.Getenv("WSMCP_WORKSPACE_ROOT"); v != "" {
		cfg.WorkspaceRoot = v
	}
	if v := os.Getenv("WSMCP_STATE_DIR"); v != "" {
		cfg.StateDir = v
	}
	if v := os.Getenv("WSMCP_RUNNER_ID"); v != "" {
		cfg.RunnerID = v
	}
	if v := os.Getenv("WSMCP_RUNNER_TYPE"); v != "" {
		cfg.RunnerType = RunnerType(v)
	}
	if v := os.Getenv("WSMCP_LISTEN_ADDR"); v != "" {
		cfg.ListenAddr = v
	}
	if v := os.Getenv("WSMCP_ADMIN_ADDR"); v != "" {
		cfg.AdminAddr = v
	}
	if v := os.Getenv("WSMCP_AUTH_TOKEN"); v != "" {
		cfg.AuthToken = v
	}
	if v := os.Getenv("WSMCP_TUNNEL"); v != "" {
		cfg.Tunnel = TunnelBackend(v)
	}
	if v := os.Getenv("WSMCP_TUNNEL_TOKEN"); v != "" {
		cfg.TunnelToken = v
	}
	if v := os.Getenv("WSMCP_TUNNEL_COMMAND"); v != "" {
		cfg.TunnelCommand = v
	}
	if v := os.Getenv("WSMCP_LOG_LEVEL"); v != "" {
		cfg.LogLevel = v
	}
	if v := os.Getenv("WSMCP_LOG_FILE"); v != "" {
		cfg.LogFile = v
	}
	if v := os.Getenv("WSMCP_MAX_FILE_SIZE"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			cfg.MaxFileSize = n
		}
	}
	if v := os.Getenv("WSMCP_DEFAULT_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.DefaultTimeout = Duration(d)
		}
	}
	if v := os.Getenv("WSMCP_EXPIRES_AFTER"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.ExpiresAfter = Duration(d)
		}
	}
	if v := os.Getenv("WSMCP_INACTIVITY_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.InactivityTTL = Duration(d)
		}
	}
	if v := os.Getenv("WSMCP_HEALTH_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.HealthInterval = Duration(d)
		}
	}
	if v := os.Getenv("WSMCP_RESTART_BACKOFF"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.RestartBackoff = Duration(d)
		}
	}
	if v := os.Getenv("WSMCP_SESSION_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.SessionTimeout = Duration(d)
		}
	}
	if v := os.Getenv("WSMCP_MAX_OUTPUT_SIZE"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			cfg.MaxOutputSize = n
		}
	}
	if v := os.Getenv("WSMCP_MAX_PROCESSES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.MaxProcesses = n
		}
	}
	if v := os.Getenv("WSMCP_DESTROY_ON_STOP"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.DestroyOnStop = b
		}
	}
	if v := os.Getenv("WSMCP_PUBLIC_PORT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.PublicPort = n
		}
	}
}

func randomID() string {
	// 8 bytes of randomness is enough for a workspace identifier; the auth
	// token is the security boundary and is generated separately.
	const hexdigits = "0123456789abcdef"
	b := make([]byte, 16)
	f, err := os.Open("/dev/urandom")
	if err == nil {
		defer f.Close()
		if _, err := f.Read(b); err == nil {
			return "ws-" + renderHex(b, hexdigits)
		}
	}
	// Fallback: timestamp-based ID (still unique enough within a host).
	return fmt.Sprintf("ws-%x", time.Now().UnixNano())
}

func renderHex(b []byte, digits string) string {
	var sb strings.Builder
	for _, x := range b {
		sb.WriteByte(digits[x>>4])
		sb.WriteByte(digits[x&0x0f])
	}
	return sb.String()
}
