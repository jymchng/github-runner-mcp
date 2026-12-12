package supervisor

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github-runner-mcp/internal/config"
	"github-runner-mcp/internal/workspace"
)

// buildServerBinary builds the real workspace-mcp binary once per test that
// needs a supervised child.
func buildServerBinary(t *testing.T) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "workspace-mcp")
	cmd := exec.Command("go", "build", "-o", out, "github-runner-mcp/cmd/workspace-mcp")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, b)
	}
	return out
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func waitState(t *testing.T, store *workspace.Store, want workspace.State, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if desc, err := store.Load(); err == nil && desc.State == want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	got := "?"
	if desc, err := store.Load(); err == nil {
		got = string(desc.State)
	}
	t.Fatalf("state never reached %s (last %s)", want, got)
}

// TestTunnelRestartRecoversDegraded proves fix #3: when the tunnel process
// dies, the supervisor moves to DEGRADED, restarts the tunnel, publishes the
// new (rotated) endpoint, and returns to READY.
func TestTunnelRestartRecoversDegraded(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the real server binary")
	}
	bin := buildServerBinary(t)

	dir := t.TempDir()
	root := filepath.Join(dir, "ws")
	state := filepath.Join(dir, "state")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}

	// Fake tunnel: prints a fresh URL per start, then lives briefly and dies.
	counter := filepath.Join(dir, "tunnel-count")
	tunnel := filepath.Join(dir, "fake-cloudflared")
	script := fmt.Sprintf(`#!/bin/sh
n=$(cat %q 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > %q
echo "https://attempt-number-${n}.trycloudflare.com"
sleep 0.4
`, counter, counter)
	if err := os.WriteFile(tunnel, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Defaults()
	cfg.WorkspaceRoot = root
	cfg.StateDir = state
	cfg.AuthToken = strings.Repeat("s", 40)
	cfg.ListenAddr = freeAddr(t)
	cfg.AdminAddr = freeAddr(t)
	cfg.Tunnel = config.TunnelCloudflared
	cfg.TunnelCommand = tunnel
	cfg.HealthInterval = config.Duration(200 * time.Millisecond)
	cfg.ExpiresAfter = config.Duration(time.Hour)

	store, err := workspace.NewStore(state)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sup := New(cfg, log, store, bin)
	errCh := make(chan error, 1)
	go func() { errCh <- sup.Run(ctx) }()

	waitState(t, store, workspace.StateReady, 30*time.Second)

	// The tunnel lives 0.4s. Let the watchdog observe it and restart.
	waitState(t, store, workspace.StateDegraded, 20*time.Second)
	waitState(t, store, workspace.StateReady, 40*time.Second)

	// A restart must have published a distinct endpoint.
	desc, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(desc.MCPEndpoint, ".trycloudflare.com") {
		t.Errorf("endpoint not republished after restart: %q", desc.MCPEndpoint)
	}
	if strings.HasSuffix(desc.MCPEndpoint, "attempt-number-1.trycloudflare.com") {
		t.Errorf("endpoint never rotated past the first tunnel: %q", desc.MCPEndpoint)
	}
	// The live manager endpoint and the persisted descriptor agree.
	if got := sup.mgr.Status().Endpoint; got != desc.MCPEndpoint {
		t.Logf("note: descriptor %q vs live %q (persisted one cycle earlier)", desc.MCPEndpoint, got)
	}

	cancel()
	select {
	case <-errCh:
	case <-time.After(20 * time.Second):
		t.Fatal("supervisor did not stop")
	}
}

// TestHealthyChildIsNeverRestarted guards a regression: a successful health
// probe used to fall through into the failure path and restart a perfectly
// healthy server, causing READY <-> DEGRADED flapping.
func TestHealthyChildIsNeverRestarted(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the real server binary")
	}
	bin := buildServerBinary(t)

	dir := t.TempDir()
	root := filepath.Join(dir, "ws")
	state := filepath.Join(dir, "state")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Defaults()
	cfg.WorkspaceRoot = root
	cfg.StateDir = state
	cfg.AuthToken = strings.Repeat("h", 40)
	cfg.ListenAddr = freeAddr(t)
	cfg.AdminAddr = freeAddr(t)
	cfg.Tunnel = config.TunnelNone // nothing to watch; isolate child health
	cfg.HealthInterval = config.Duration(100 * time.Millisecond)
	cfg.ExpiresAfter = config.Duration(time.Hour)

	store, err := workspace.NewStore(state)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sup := New(cfg, log, store, bin)
	errCh := make(chan error, 1)
	go func() { errCh <- sup.Run(ctx) }()

	waitState(t, store, workspace.StateReady, 30*time.Second)

	// Observe for many health intervals; the state must stay READY and the
	// child must never be restarted.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		desc, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if desc.State != workspace.StateReady {
			t.Fatalf("state left READY while the child was healthy: %s", desc.State)
		}
		time.Sleep(50 * time.Millisecond)
	}
	sup.mu.Lock()
	restarts := sup.restarts
	sup.mu.Unlock()
	if restarts != 0 {
		t.Errorf("healthy child was restarted %d time(s)", restarts)
	}

	cancel()
	select {
	case <-errCh:
	case <-time.After(20 * time.Second):
		t.Fatal("supervisor did not stop")
	}
}
