package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestLoadWorkflowConfig loads the exact JSON shape the deployment workflows
// write. Regression: the fields were bare time.Duration, which is an integer
// in JSON, so "expires_after": "120m" failed to parse and every deployment
// mode died at startup.
func TestLoadWorkflowConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := `{
      "workspace_id": "ws-hosted-12345",
      "workspace_root": "/tmp/ws",
      "state_dir": "/tmp/ws/.workspace",
      "runner_type": "github-hosted",
      "listen_addr": "127.0.0.1:8080",
      "admin_addr": "127.0.0.1:9100",
      "auth_token": "0123456789abcdef0123456789abcdef",
      "tunnel": "cloudflared",
      "expires_after": "120m",
      "log_level": "info"
    }`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.ExpiresAfter.Duration(); got != 120*time.Minute {
		t.Errorf("expires_after = %s, want 2h", got)
	}
	if cfg.WorkspaceID != "ws-hosted-12345" {
		t.Errorf("workspace_id = %q", cfg.WorkspaceID)
	}
}

func TestDurationJSON(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{`"24h"`, 24 * time.Hour},
		{`"500ms"`, 500 * time.Millisecond},
		{`"120m"`, 120 * time.Minute},
		{`"0"`, 0},
		{`0`, 0},
		{`7200000000000`, 2 * time.Hour}, // integer nanoseconds (legacy encoding)
		{`null`, 0},
	}
	for _, c := range cases {
		var d Duration
		if err := json.Unmarshal([]byte(c.in), &d); err != nil {
			t.Errorf("Unmarshal(%s): %v", c.in, err)
			continue
		}
		if d.Duration() != c.want {
			t.Errorf("Unmarshal(%s) = %s, want %s", c.in, d.Duration(), c.want)
		}
	}

	var bad Duration
	if err := json.Unmarshal([]byte(`"not-a-duration"`), &bad); err == nil {
		t.Error("expected an error for an invalid duration string")
	}
	if err := json.Unmarshal([]byte(`true`), &bad); err == nil {
		t.Error("expected an error for a boolean")
	}
}

func TestDurationMarshalJSON(t *testing.T) {
	b, err := json.Marshal(Duration(90 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `"1h30m0s"` {
		t.Errorf("Marshal = %s, want \"1h30m0s\"", b)
	}
}

// TestValidateRejectsNonPositiveTimers ensures a zero interval (which panics
// time.NewTicker in the supervisor) is rejected at load time.
func TestValidateRejectsNonPositiveTimers(t *testing.T) {
	cfg := Defaults()
	cfg.AuthToken = "0123456789abcdef0123456789abcdef"
	cfg.WorkspaceRoot = t.TempDir()
	cfg.HealthInterval = 0
	if err := cfg.Validate(); err == nil {
		t.Error("expected an error for a zero health_interval")
	}
	cfg.HealthInterval = Duration(10 * time.Second)
	if err := cfg.Validate(); err != nil {
		t.Errorf("valid config rejected: %v", err)
	}
}

func TestMarshalRedactsSecrets(t *testing.T) {
	cfg := Defaults()
	cfg.AuthToken = "0123456789abcdef0123456789abcdef"
	cfg.TunnelToken = "tunnel-secret"
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["auth_token"] != "" {
		t.Errorf("auth_token serialized as %v, want empty", m["auth_token"])
	}
	if got := string(b); strings.Contains(got, cfg.AuthToken) || strings.Contains(got, "tunnel-secret") {
		t.Errorf("secrets leaked in serialized config: %s", got)
	}
	// Duration fields render as strings, not integers.
	if m["expires_after"] != "6h0m0s" {
		t.Errorf("expires_after = %v", m["expires_after"])
	}
}

func TestEnvOverridesApply(t *testing.T) {
	t.Setenv("WSMCP_HEALTH_INTERVAL", "250ms")
	t.Setenv("WSMCP_EXPIRES_AFTER", "3h")
	t.Setenv("WSMCP_MAX_PROCESSES", "7")
	cfg := Defaults()
	applyEnv(&cfg)
	if cfg.HealthInterval.Duration() != 250*time.Millisecond {
		t.Errorf("health_interval = %s", cfg.HealthInterval.Duration())
	}
	if cfg.ExpiresAfter.Duration() != 3*time.Hour {
		t.Errorf("expires_after = %s", cfg.ExpiresAfter.Duration())
	}
	if cfg.MaxProcesses != 7 {
		t.Errorf("max_processes = %d", cfg.MaxProcesses)
	}
}
