// Package connectivity manages the externally reachable MCP endpoint: IP
// discovery plus tunnel lifecycle (cloudflared quick tunnel by default).
package connectivity

import (
	"bufio"
	"context"
	"fmt"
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
var trycloudflareURL = regexp.MustCompile(`https://[-a-zA-Z0-9]+\.trycloudflare\.com`)

var ngrokURL = regexp.MustCompile(`https://[-a-zA-Z0-9]+\.ngrok(-free)?\.(app|dev|io)`)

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
}

// NewManager builds a Manager for cfg.
func NewManager(cfg config.Config) *Manager {
	return &Manager{cfg: cfg, backend: cfg.Tunnel}
}

// Start brings up the configured backend and blocks until an endpoint is
// published or the timeout expires. For TunnelNone it records local addresses
// only.
func (m *Manager) Start(ctx context.Context) error {
	m.collectAddresses(ctx)

	switch m.cfg.Tunnel {
	case config.TunnelNone:
		m.setNote("tunnel disabled; endpoint only reachable on the runner itself")
		m.setEndpoint(fmt.Sprintf("http://%s/mcp", m.cfg.ListenAddr))
		return nil
	case config.TunnelDirect:
		ip := ""
		if len(m.addresses.PrivateIPv4) > 0 {
			ip = m.addresses.PrivateIPv4[0]
		}
		if m.addresses.PublicIPv4 != "" {
			ip = m.addresses.PublicIPv4
		}
		if ip == "" {
			return fmt.Errorf("direct backend: no usable IP address found")
		}
		m.setNote("direct binding; TLS must be terminated by an operator proxy")
		m.setEndpoint(fmt.Sprintf("http://%s:%d/mcp", ip, m.cfg.PublicPort))
		return nil
	case config.TunnelCloudflared, config.TunnelNgrok:
		return m.runCommandTunnel(ctx)
	case config.TunnelTailscale:
		return m.runTailscale(ctx)
	default:
		return fmt.Errorf("unsupported tunnel backend %q", m.cfg.Tunnel)
	}
}

// collectAddresses refreshes IP discovery data.
func (m *Manager) collectAddresses(ctx context.Context) {
	groups := networking.PrivateAddresses()
	pub := networking.PublicAddresses(ctx, 5*time.Second)
	groups.PublicIPv4 = pub.PublicIPv4
	groups.PublicIPv6 = pub.PublicIPv6
	// Hosted runners are Azure VMs; probe IMDS briefly to label the runner.
	if info, err := networking.ProbeAzureIMDS(ctx, 2*time.Second); err == nil {
		m.mu.Lock()
		m.imds = info
		m.mu.Unlock()
	}
	m.mu.Lock()
	m.addresses = groups
	m.mu.Unlock()
}

// runCommandTunnel starts cloudflared/ngrok and parses the public URL from its
// output.
func (m *Manager) runCommandTunnel(ctx context.Context) error {
	var cmd *exec.Cmd
	var urlRe *regexp.Regexp
	switch m.cfg.Tunnel {
	case config.TunnelCloudflared:
		args := []string{"tunnel", "--url", "http://" + m.cfg.ListenAddr, "--no-autoupdate"}
		args = append(args, m.cfg.TunnelExtra...)
		cmd = exec.CommandContext(ctx, "cloudflared", args...)
		urlRe = trycloudflareURL
	case config.TunnelNgrok:
		args := []string{"http", m.cfg.ListenAddr}
		if m.cfg.TunnelToken != "" {
			args = append([]string{"config", "add-authtoken", m.cfg.TunnelToken}, []string{}...)
			// Two-phase: configure then start. Simpler: pass token via env is
			// not supported by ngrok v3; run config first.
			cfg := exec.Command("ngrok", "config", "add-authtoken", m.cfg.TunnelToken)
			cfg.Stdout = nil
			cfg.Stderr = nil
			_ = cfg.Run() // best effort; ngrok may already be configured
			args = []string{"http", m.cfg.ListenAddr}
		}
		args = append(args, m.cfg.TunnelExtra...)
		cmd = exec.CommandContext(ctx, "ngrok", args...)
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

	endpointCh := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			if u := urlRe.FindString(sc.Text()); u != "" {
				endpointCh <- u
				return
			}
		}
	}()
	go func() {
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			if u := urlRe.FindString(sc.Text()); u != "" {
				select {
				case endpointCh <- u:
				default:
				}
				return
			}
		}
	}()

	select {
	case url := <-endpointCh:
		m.setEndpoint(url)
		m.setNote("tunnel running; endpoint published from " + string(m.cfg.Tunnel))
		return nil
	case <-time.After(90 * time.Second):
		_ = cmd.Process.Kill()
		return fmt.Errorf("timed out waiting for %s tunnel URL", m.cfg.Tunnel)
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		return ctx.Err()
	}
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
	m.setEndpoint(fmt.Sprintf("http://%s:%d/mcp", ip, m.cfg.PublicPort))
	return nil
}

// Monitor watches the tunnel process; when cloudflared dies it marks the
// status not-running (the supervisor reacts by restarting the workspace
// server stack or going DEGRADED).
func (m *Manager) Monitor(ctx context.Context) {
	go func() {
		m.mu.Lock()
		cmd := m.cmd
		m.mu.Unlock()
		if cmd == nil || cmd.Process == nil {
			return
		}
		err := cmd.Wait()
		m.mu.Lock()
		m.running = false
		if err != nil && ctx.Err() == nil {
			m.note = fmt.Sprintf("tunnel exited: %v", err)
		}
		m.mu.Unlock()
	}()
}

// Stop terminates the tunnel process.
func (m *Manager) Stop() {
	m.mu.Lock()
	cmd := m.cmd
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
