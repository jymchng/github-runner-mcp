// Package connectivity manages the externally reachable MCP endpoint: IP
// discovery plus tunnel lifecycle (cloudflared quick tunnel by default).
package connectivity

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github-runner-mcp/internal/config"
	"github-runner-mcp/internal/networking"
)

// Status describes the current connectivity state.
type Status struct {
	Backend    string                   `json:"backend"`
	Endpoint   string                   `json:"endpoint,omitempty"` // externally reachable MCP endpoint (no secrets)
	Running    bool                     `json:"running"`
	LastChange time.Time                `json:"last_change,omitempty"`
	Addresses  networking.AddressGroups `json:"addresses"`
	IMDS       *networking.IMDSInfo     `json:"azure_imds,omitempty"`
	Note       string                   `json:"note,omitempty"`
}

// trycloudflareURL matches the quick-tunnel URL printed by cloudflared.
// Quick-tunnel hostnames always carry at least three dash-separated words
// (e.g. "lat-rogers-parade-filing"), which excludes API endpoints like
// "api.trycloudflare.com" that appear inside error messages.
var trycloudflareURL = regexp.MustCompile(`https://(?:[a-z0-9]+-){2,}[a-z0-9]+\.trycloudflare\.com`)

// ngrokURL matches the public URL printed by ngrok.
var ngrokURL = regexp.MustCompile(`https://(?:[a-z0-9]+-)*[a-z0-9]+\.ngrok(-free)?\.(app|dev|io)`)

// anyTunnelHost matches the https host printed by a named cloudflared tunnel,
// which can be on any proxied domain (not just trycloudflare.com).
var anyTunnelHost = regexp.MustCompile(`https://[a-z0-9][a-z0-9.-]*\.[a-z]{2,}(?::[0-9]+)?`)

// Manager owns the tunnel process and the published endpoint.
type Manager struct {
	cfg config.Config

	mu         sync.Mutex
	cmd        *exec.Cmd
	backend    config.TunnelBackend
	endpoint   string
	running    bool
	lastChange time.Time
	note       string
	addresses  networking.AddressGroups
	imds       *networking.IMDSInfo
	logTail    *tailRing
	watch      func() // invoked when the watched tunnel process exits
}

// OnExit registers a callback invoked after the tunnel process exits. The
// callback runs on the monitor goroutine and must not block.
func (m *Manager) OnExit(fn func()) {
	m.mu.Lock()
	m.watch = fn
	m.mu.Unlock()
}

// NewManager builds a Manager for cfg.
func NewManager(cfg config.Config) *Manager {
	return &Manager{cfg: cfg, backend: cfg.Tunnel}
}

// Start brings up the configured backend and blocks until an endpoint is
// published or the timeout expires. For TunnelNone it records local addresses
// only.
//
// Local interface addresses are collected synchronously (fast); the public-IP
// and Azure IMDS probes involve network round-trips and are refreshed in the
// background, so they never delay a tunnel start or restart.
func (m *Manager) Start(ctx context.Context) error {
	m.collectLocalAddresses()
	m.refreshExternalAddresses(ctx)

	switch m.cfg.Tunnel {
	case config.TunnelNone:
		m.setNote("tunnel disabled; endpoint only reachable on the runner itself")
		m.setEndpoint(fmt.Sprintf("http://%s", m.cfg.ListenAddr))
		return nil
	case config.TunnelDirect:
		m.mu.Lock()
		ip := ""
		if len(m.addresses.PrivateIPv4) > 0 {
			ip = m.addresses.PrivateIPv4[0]
		}
		if m.addresses.PublicIPv4 != "" {
			ip = m.addresses.PublicIPv4
		}
		m.mu.Unlock()
		if ip == "" {
			return fmt.Errorf("direct backend: no usable IP address found")
		}
		m.setNote("direct binding; TLS must be terminated by an operator proxy")
		m.setEndpoint(fmt.Sprintf("http://%s:%d", ip, m.cfg.PublicPort))
		return nil
	case config.TunnelCloudflared, config.TunnelNgrok:
		return m.runCommandTunnel(ctx)
	case config.TunnelTailscale:
		return m.runTailscale(ctx)
	default:
		return fmt.Errorf("unsupported tunnel backend %q", m.cfg.Tunnel)
	}
}

// collectLocalAddresses records the machine's interface addresses (no I/O).
func (m *Manager) collectLocalAddresses() {
	groups := networking.PrivateAddresses()
	m.mu.Lock()
	groups.PublicIPv4 = m.addresses.PublicIPv4
	groups.PublicIPv6 = m.addresses.PublicIPv6
	m.addresses = groups
	m.mu.Unlock()
}

// refreshExternalAddresses discovers the public egress IP and probes Azure
// IMDS in the background, publishing them when the probes finish.
func (m *Manager) refreshExternalAddresses(ctx context.Context) {
	go func() {
		pub := networking.PublicAddresses(ctx, 5*time.Second)
		var imds *networking.IMDSInfo
		if info, err := networking.ProbeAzureIMDS(ctx, 2*time.Second); err == nil {
			imds = info
		}
		m.mu.Lock()
		m.addresses.PublicIPv4 = pub.PublicIPv4
		m.addresses.PublicIPv6 = pub.PublicIPv6
		if imds != nil {
			m.imds = imds
		}
		m.mu.Unlock()
	}()
}

// tunnelBin resolves the tunnel binary for the command-based backends.
func (m *Manager) tunnelBin(def string) string {
	if m.cfg.TunnelCommand != "" {
		return m.cfg.TunnelCommand
	}
	return def
}

// runCommandTunnel starts cloudflared/ngrok and parses the public URL from its
// output.
func (m *Manager) runCommandTunnel(ctx context.Context) error {
	var cmd *exec.Cmd
	var urlRe *regexp.Regexp
	switch m.cfg.Tunnel {
	case config.TunnelCloudflared:
		args := []string{"tunnel", "--url", "http://" + m.cfg.ListenAddr, "--no-autoupdate"}
		if m.cfg.TunnelToken != "" {
			// Named tunnel: much more reliable than an unauthenticated quick
			// tunnel, which Cloudflare rate-limits per egress IP (HTTP 429 on
			// shared CI runners). The token carries the DNS route, so we read
			// the hostname from the tunnel's own output.
			args = append(args, "--token", m.cfg.TunnelToken)
			urlRe = anyTunnelHost
		} else {
			urlRe = trycloudflareURL
		}
		args = append(args, m.cfg.TunnelExtra...)
		cmd = exec.CommandContext(ctx, m.tunnelBin("cloudflared"), args...)
	case config.TunnelNgrok:
		args := []string{"http", m.cfg.ListenAddr}
		if m.cfg.TunnelToken != "" {
			// ngrok v3 takes the authtoken via its config file; run config
			// first (best effort - it may already be configured).
			cfg := exec.Command(m.tunnelBin("ngrok"), "config", "add-authtoken", m.cfg.TunnelToken)
			cfg.Stdout = nil
			cfg.Stderr = nil
			_ = cfg.Run()
		}
		args = append(args, m.cfg.TunnelExtra...)
		cmd = exec.CommandContext(ctx, m.tunnelBin("ngrok"), args...)
		urlRe = ngrokURL
	}

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("tunnel stderr pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("tunnel stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start tunnel (%s): %w", m.cfg.Tunnel, err)
	}

	m.mu.Lock()
	m.cmd = cmd
	m.mu.Unlock()

	// Keep the tail of the tunnel's output so a failure explains itself. The
	// scanner loops already read every line; they feed this ring buffer (and
	// look for the URL on the way through).
	tail := newTailRing(40)
	m.mu.Lock()
	m.logTail = tail
	m.mu.Unlock()

	endpointCh := make(chan string, 1)
	exitedCh := make(chan exitInfo, 1)
	scan := func(r io.Reader) {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			tail.add(line)
			if u := urlRe.FindString(line); u != "" {
				select {
				case endpointCh <- u:
				default:
				}
				return
			}
		}
	}
	go scan(stdout)
	go scan(stderr)

	// Detect early death (bad token, rate limit, missing binary at exec time):
	// waiting the full timeout wastes minutes and hides the reason. Watch the
	// process handle rather than calling Wait (Monitor owns Wait).
	go func() {
		state, err := cmd.Process.Wait()
		exitedCh <- exitInfo{state: state, err: err}
	}()

	select {
	case url := <-endpointCh:
		m.setEndpoint(url)
		m.setNote("tunnel running; endpoint published from " + string(m.cfg.Tunnel))
		return nil
	case info := <-exitedCh:
		// Give the scanners a moment to drain the process's final output.
		time.Sleep(100 * time.Millisecond)
		detail := ""
		if info.err != nil {
			detail = ": " + info.err.Error()
		}
		return fmt.Errorf("%s tunnel exited before publishing a URL%s; last output:\n%s",
			m.cfg.Tunnel, detail, tail.String())
	case <-time.After(90 * time.Second):
		_ = cmd.Process.Kill()
		return fmt.Errorf("timed out waiting for %s tunnel URL; last output:\n%s",
			m.cfg.Tunnel, tail.String())
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		return ctx.Err()
	}
}

// exitInfo reports how a tunnel process terminated.
type exitInfo struct {
	state *os.ProcessState
	err   error
}

// tailRing keeps the last N lines of a process's output.
type tailRing struct {
	mu    sync.Mutex
	lines []string
	max   int
}

func newTailRing(max int) *tailRing { return &tailRing{max: max} }

func (t *tailRing) add(line string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lines = append(t.lines, line)
	if len(t.lines) > t.max {
		t.lines = t.lines[len(t.lines)-t.max:]
	}
}

func (t *tailRing) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.lines) == 0 {
		return "(no output)"
	}
	return strings.Join(t.lines, "\n")
}

// LogTail returns the last lines of tunnel output, for diagnostics.
func (m *Manager) LogTail() string {
	m.mu.Lock()
	t := m.logTail
	m.mu.Unlock()
	if t == nil {
		return ""
	}
	return t.String()
}

// runTailscale brings up tailscale and reports the tailnet endpoint.
func (m *Manager) runTailscale(ctx context.Context) error {
	if m.cfg.TunnelToken == "" {
		return fmt.Errorf("tailscale backend requires WSMCP_TUNNEL_TOKEN (tailscale OAuth auth key)")
	}
	if err := exec.CommandContext(ctx, "tailscale", "up", "--auth-key", m.cfg.TunnelToken, "--hostname", "workspace-"+m.cfg.WorkspaceID).Run(); err != nil {
		return fmt.Errorf("tailscale up: %w", err)
	}
	out, err := exec.CommandContext(ctx, "tailscale", "ip", "-4").Output()
	if err != nil {
		return fmt.Errorf("tailscale ip: %w", err)
	}
	ip := strings.TrimSpace(string(out))
	if ip == "" {
		return fmt.Errorf("tailscale reported no IPv4 address")
	}
	m.setNote("tailscale; endpoint reachable only inside the tailnet")
	m.setEndpoint(fmt.Sprintf("http://%s:%d", ip, m.cfg.PublicPort))
	return nil
}

// Managed reports whether the backend runs a child process the supervisor can
// restart (command tunnels). The none/direct/tailscale backends have no
// supervised process to watch.
func (m *Manager) Managed() bool {
	switch m.cfg.Tunnel {
	case config.TunnelCloudflared, config.TunnelNgrok:
		return true
	default:
		return false
	}
}

// Restart stops the current tunnel process (if any) and starts a new one,
// replacing the published endpoint. The caller must be a supervised backend
// (Managed reports true). Restart is not safe to call concurrently with
// another Restart.
func (m *Manager) Restart(ctx context.Context) error {
	m.Stop()
	// Give the OS a moment to reap the old process before the new one binds
	// the same local target and prints a fresh URL.
	time.Sleep(250 * time.Millisecond)
	m.mu.Lock()
	m.cmd = nil
	m.running = false
	m.endpoint = ""
	m.mu.Unlock()
	return m.Start(ctx)
}

// Monitor watches the tunnel process; when cloudflared dies it marks the
// status not-running, which the supervisor's tunnel watchdog turns into a
// restart. Call it again after Restart to watch the new process.
func (m *Manager) Monitor(ctx context.Context) {
	m.mu.Lock()
	cmd := m.cmd
	m.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	go func() {
		err := cmd.Wait()
		m.mu.Lock()
		// Only clear Running if this is still the current process: a restart
		// may have replaced cmd while Wait was pending.
		if m.cmd == cmd {
			m.running = false
			if err != nil && ctx.Err() == nil {
				m.note = fmt.Sprintf("tunnel exited: %v", err)
			}
		}
		// Read the callback at exit time, not capture time: OnExit may be
		// registered after Monitor (the supervisor does exactly that).
		watch := m.watch
		m.mu.Unlock()
		if watch != nil {
			watch()
		}
	}()
}

// Stop terminates the tunnel process and stops tracking it, so the exit
// callback does not treat this deliberate stop as a tunnel crash.
func (m *Manager) Stop() {
	m.mu.Lock()
	cmd := m.cmd
	m.cmd = nil
	m.running = false
	m.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// Status returns a snapshot of connectivity state.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return Status{
		Backend:    string(m.backend),
		Endpoint:   m.endpoint,
		Running:    m.running,
		LastChange: m.lastChange,
		Addresses:  m.addresses,
		IMDS:       m.imds,
		Note:       m.note,
	}
}

// Endpoint returns the published external endpoint ("" before Start).
func (m *Manager) Endpoint() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.endpoint
}

// setEndpoint publishes the externally reachable base URL, without a trailing
// "/mcp": every backend reports the same shape, and clients append the MCP
// path themselves (see docs/operations.md).
func (m *Manager) setEndpoint(u string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.endpoint = u
	m.running = true
	m.lastChange = time.Now().UTC()
}

func (m *Manager) setNote(n string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.note = n
}
