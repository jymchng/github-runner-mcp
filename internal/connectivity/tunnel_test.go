package connectivity

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github-runner-mcp/internal/config"
)

// fakeTunnel writes a shell script that prints a quick-tunnel URL, then either
// sleeps (normal tunnel) or exits (dying tunnel). Each start prints a unique
// URL when $TUNNEL_COUNTER is used as a suffix.
func fakeTunnel(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "fake-cloudflared")
	script := "#!/bin/sh\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func testConfig(t *testing.T, bin string) config.Config {
	t.Helper()
	cfg := config.Defaults()
	cfg.Tunnel = config.TunnelCloudflared
	cfg.TunnelCommand = bin
	cfg.ListenAddr = "127.0.0.1:1" // never dialed by the fake
	cfg.WorkspaceRoot = t.TempDir()
	return cfg
}

func TestStartPublishesQuickTunnelURL(t *testing.T) {
	dir := t.TempDir()
	// Long-lived tunnel: the test asserts the endpoint is published while the
	// process is alive. Under -race the interpreter is slow to start, so the
	// fake must outlive the assertions.
	bin := fakeTunnel(t, dir, `echo "INF |  https://alpha-beta-gamma.trycloudflare.com  |" ; sleep 60`)
	m := NewManager(testConfig(t, bin))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := m.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer m.Stop()

	st := m.Status()
	if !st.Running {
		t.Errorf("Running = false, want true")
	}
	if st.Endpoint != "https://alpha-beta-gamma.trycloudflare.com" {
		t.Errorf("Endpoint = %q", st.Endpoint)
	}
	if !m.Managed() {
		t.Errorf("Managed() = false for cloudflared")
	}
}

func TestMonitorDetectsDeath(t *testing.T) {
	dir := t.TempDir()
	bin := fakeTunnel(t, dir, `echo "https://dying-one-now.trycloudflare.com"; sleep 0.2`)
	m := NewManager(testConfig(t, bin))
	ctx := context.Background()

	if err := m.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	fired := make(chan struct{}, 1)
	m.OnExit(func() { fired <- struct{}{} })
	m.Monitor(ctx)

	select {
	case <-fired:
	case <-time.After(10 * time.Second):
		t.Fatal("exit callback never fired")
	}
	waitFor(t, "running=false after death", func() bool { return !m.Status().Running })
}

func TestRestartPublishesNewEndpoint(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "count")
	bin := fakeTunnel(t, dir, `
n=$(cat "`+counter+`" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > "`+counter+`"
echo "https://tunnel-quick-${n}.trycloudflare.com"
sleep 30`)

	m := NewManager(testConfig(t, bin))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := m.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	first := m.Status().Endpoint
	if first != "https://tunnel-quick-1.trycloudflare.com" {
		t.Fatalf("first endpoint = %q", first)
	}

	if err := m.Restart(ctx); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	defer m.Stop()
	second := m.Status().Endpoint
	if second != "https://tunnel-quick-2.trycloudflare.com" {
		t.Fatalf("second endpoint = %q, want tunnel-2", second)
	}
	if !m.Status().Running {
		t.Errorf("Running = false after restart")
	}
}

func TestRestartKeepsMonitorOnNewProcess(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "count")
	// Exits quickly so the exit callback fires for the replacement process.
	bin := fakeTunnel(t, dir, `
n=$(cat "`+counter+`" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > "`+counter+`"
echo "https://short-lived-${n}.trycloudflare.com"
sleep 0.3`)

	cfg := testConfig(t, bin)
	cfg.TunnelCommand = bin
	m := NewManager(cfg)
	ctx := context.Background()

	if err := m.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	fired := make(chan struct{}, 4)
	m.OnExit(func() { fired <- struct{}{} })
	m.Monitor(ctx)
	<-fired // original process exits

	if err := m.Restart(ctx); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	m.Monitor(ctx) // re-arm for the new process

	select {
	case <-fired:
	case <-time.After(10 * time.Second):
		t.Fatal("replacement tunnel exit was not detected")
	}
	if strings.Contains(m.Status().Endpoint, "short-lived-0") {
		t.Errorf("endpoint not updated on restart: %q", m.Status().Endpoint)
	}
}

func TestQuickTunnelURLPattern(t *testing.T) {
	match := []string{
		"https://removing-continues-changelog-fusion.trycloudflare.com",
		"https://lat-rogers-parade-filing.trycloudflare.com",
		"INF |  https://a-b-c.trycloudflare.com  |",
	}
	noMatch := []string{
		// API host inside an error message: not a quick-tunnel URL.
		`Post "https://api.trycloudflare.com/tunnel": dial tcp: i/o timeout`,
		"https://trycloudflare.com",
		"https://a-b.trycloudflare.com", // too few words to be a quick tunnel
		"https://example.com",
	}
	for _, s := range match {
		if got := trycloudflareURL.FindString(s); got == "" {
			t.Errorf("expected a match in %q", s)
		}
	}
	for _, s := range noMatch {
		if got := trycloudflareURL.FindString(s); got != "" {
			t.Errorf("unexpected match %q in %q", got, s)
		}
	}
}

func TestTimeoutDiagnosticsIncludeOutput(t *testing.T) {
	// A tunnel that never prints a URL must report what it did print.
	dir := t.TempDir()
	bin := fakeTunnel(t, dir, `echo "ERR failed to request quick Tunnel: connection refused" >&2; sleep 60`)
	cfg := testConfig(t, bin)
	m := NewManager(cfg)
	m.mu.Lock()
	m.cfg.Tunnel = config.TunnelNgrok // make the test's 90s wait irrelevant: use a stub deadline below
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err := m.Start(ctx)
	if err == nil {
		t.Fatal("expected Start to fail")
	}
	m.Stop()

	tail := m.LogTail()
	if !strings.Contains(tail, "connection refused") {
		t.Errorf("LogTail() = %q, want the tunnel's error output", tail)
	}
	// The real timeout path embeds the tail in the error.
	if strings.Contains(err.Error(), "timed out") && !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("timeout error omits tunnel output: %v", err)
	}
}

func TestEndpointShapeIsConsistent(t *testing.T) {
	// Every backend must publish a base URL without "/mcp"; clients append the
	// MCP path. cloudflared used to be the only backend following this rule.
	dir := t.TempDir()

	// TunnelNone: local endpoint.
	cfg := testConfig(t, fakeTunnel(t, dir, `sleep 60`))
	cfg.Tunnel = config.TunnelNone
	m := NewManager(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Start(ctx); err != nil {
		t.Fatalf("none: %v", err)
	}
	if got := m.Endpoint(); strings.HasSuffix(got, "/mcp") {
		t.Errorf("none endpoint = %q, want a base URL without /mcp", got)
	}
	if got := m.Endpoint(); !strings.HasSuffix(got, cfg.ListenAddr) {
		t.Errorf("none endpoint = %q, want it to end with the listen addr", got)
	}

	// Direct: base URL too.
	cfg2 := testConfig(t, fakeTunnel(t, dir, `sleep 60`))
	cfg2.Tunnel = config.TunnelDirect
	m2 := NewManager(cfg2)
	if err := m2.Start(ctx); err != nil {
		t.Skipf("direct backend unavailable in this environment: %v", err)
	}
	if got := m2.Endpoint(); strings.HasSuffix(got, "/mcp") {
		t.Errorf("direct endpoint = %q, want a base URL without /mcp", got)
	}
}

func TestStartFailsFastWhenTunnelExits(t *testing.T) {
	// A tunnel that dies immediately (bad token, 429) must fail at once with
	// its output, not after the 90s URL timeout.
	dir := t.TempDir()
	bin := fakeTunnel(t, dir, `echo "ERR quick tunnel provisioning failed with status 429" >&2; exit 1`)
	m := NewManager(testConfig(t, bin))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	err := m.Start(ctx)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected Start to fail")
	}
	if elapsed > 5*time.Second {
		t.Errorf("Start took %s; should fail fast when the tunnel exits", elapsed)
	}
	if !strings.Contains(err.Error(), "429") {
		t.Errorf("error omits tunnel output: %v", err)
	}
}

func TestManagedBackends(t *testing.T) {
	cases := map[config.TunnelBackend]bool{
		config.TunnelCloudflared: true,
		config.TunnelNgrok:       true,
		config.TunnelNone:        false,
		config.TunnelDirect:      false,
		config.TunnelTailscale:   false,
	}
	for backend, want := range cases {
		cfg := config.Defaults()
		cfg.Tunnel = backend
		if got := NewManager(cfg).Managed(); got != want {
			t.Errorf("Managed(%s) = %v, want %v", backend, got, want)
		}
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}
