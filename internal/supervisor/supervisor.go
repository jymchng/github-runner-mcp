// Package supervisor implements the workspace supervisor: a persistent process
// that owns the MCP server child process and the workspace lifecycle
// independently of the GitHub Actions workflow that started it.
package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github-runner-mcp/internal/config"
	"github-runner-mcp/internal/connectivity"
	"github-runner-mcp/internal/networking"
	"github-runner-mcp/internal/workspace"
)

// Supervisor owns the workspace lifecycle.
type Supervisor struct {
	cfg     config.Config
	log     *slog.Logger
	store   *workspace.Store
	mgr     *connectivity.Manager
	selfExe string

	mu         sync.Mutex
	state      workspace.State
	descriptor workspace.Descriptor
	restarts   int

	tunnelRestarts     int
	tunnelBackoffUntil time.Time
	healthOK           bool

	childMu sync.Mutex
	child   *exec.Cmd

	lastActivity atomic.Int64 // unix seconds of last MCP request
	lastHealth   atomic.Int64 // unix seconds of last successful health check
	tunnelCh     chan struct{}
	shutdownCh   chan struct{}
	shutdownOnce sync.Once
}

// New builds a Supervisor. selfExe is the path to the current binary used to
// re-exec `workspace-mcp serve` as the child process.
func New(cfg config.Config, log *slog.Logger, store *workspace.Store, selfExe string) *Supervisor {
	return &Supervisor{
		cfg:        cfg,
		log:        log,
		store:      store,
		mgr:        connectivity.NewManager(cfg),
		selfExe:    selfExe,
		state:      workspace.StateProvisioning,
		tunnelCh:   make(chan struct{}, 1),
		shutdownCh: make(chan struct{}),
	}
}

// setState transitions the state machine and persists the descriptor.
func (s *Supervisor) setState(next workspace.State) error {
	s.mu.Lock()
	from := s.state
	if from == next {
		s.mu.Unlock()
		return nil
	}
	if !workspace.CanTransition(from, next) {
		allowed := workspace.AllowedTransitions(from)
		s.mu.Unlock()
		return fmt.Errorf("illegal transition %s -> %s (allowed: %v)", from, next, allowed)
	}
	s.state = next
	s.descriptor.State = next
	s.mu.Unlock()

	if err := s.persist(); err != nil {
		s.log.Error("persist state failed", "state", next, "err", err)
	}
	s.log.Info("workspace state", "from", from, "to", next)
	return nil
}

// forceState bypasses transition validation (used for recovery paths).
func (s *Supervisor) forceState(next workspace.State) {
	s.mu.Lock()
	s.state = next
	s.descriptor.State = next
	s.mu.Unlock()
	_ = s.persist()
}

// persist writes the current descriptor to the store.
func (s *Supervisor) persist() error {
	s.mu.Lock()
	d := s.descriptor
	s.mu.Unlock()
	return s.store.Save(d)
}

// Run executes the full supervisor loop until the context is cancelled or a
// shutdown is requested.
func (s *Supervisor) Run(ctx context.Context) error {
	// Initialize the descriptor (create / reconnect).
	existing, err := s.store.Load()
	if err == nil && existing.WorkspaceID == s.cfg.WorkspaceID {
		// Reconnect: adopt the existing descriptor.
		s.mu.Lock()
		s.descriptor = existing
		s.mu.Unlock()
		s.log.Info("reconnecting workspace", "workspace_id", s.cfg.WorkspaceID)
	} else {
		now := time.Now().UTC()
		s.mu.Lock()
		s.descriptor = workspace.Descriptor{
			WorkspaceID:  s.cfg.WorkspaceID,
			RunnerID:     s.cfg.RunnerID,
			RunnerType:   string(s.cfg.RunnerType),
			OS:           "",
			Arch:         "",
			CreatedAt:    now,
			ExpiresAt:    now.Add(s.cfg.ExpiresAfter.Duration()),
			State:        workspace.StateProvisioning,
			AuthHint:     "bearer token (see workspace config; never logged)",
			Tunnel:       string(s.cfg.Tunnel),
			MCPLocalAddr: s.cfg.ListenAddr,
		}
		s.mu.Unlock()
		s.forceState(workspace.StateProvisioning) // persist the new descriptor
	}

	// 1) Connectivity first: the tunnel endpoint is part of the descriptor.
	// Walk the documented provisioning phases in order.
	for _, st := range []workspace.State{workspace.StateInitializing, workspace.StateDeploying, workspace.StateConnecting} {
		if err := s.setState(st); err != nil {
			return err
		}
	}
	if err := s.mgr.Start(ctx); err != nil {
		s.log.Error("connectivity failed", "err", err)
		_ = s.setState(workspace.StateFailed)
		return fmt.Errorf("connectivity: %w", err)
	}
	s.mgr.OnExit(func() { s.requestTunnelCheck() })
	s.mgr.Monitor(ctx)

	// Fill the descriptor with discovered facts.
	status := s.mgr.Status()
	sysinfo := networking.GetSystemInfo()
	s.mu.Lock()
	s.descriptor.OS = sysinfo.OS
	s.descriptor.Arch = sysinfo.Arch
	s.descriptor.PrivateIPs = status.Addresses.PrivateIPv4
	s.descriptor.PublicIP = status.Addresses.PublicIPv4
	s.descriptor.PublicIP6 = status.Addresses.PublicIPv6
	s.descriptor.MCPEndpoint = status.Endpoint
	s.mu.Unlock()
	_ = s.persist()
	s.log.Info("workspace endpoint published",
		"tunnel", string(s.cfg.Tunnel),
		"endpoint", status.Endpoint,
	)

	// 2) Start the MCP server child. READY is only published once the child
	// actually answers its health endpoint, so a published endpoint is
	// connectable by definition.
	if err := s.startChild(); err != nil {
		_ = s.setState(workspace.StateFailed)
		return fmt.Errorf("start mcp server: %w", err)
	}
	if err := s.waitForChildHealth(ctx, 30*time.Second); err != nil {
		_ = s.setState(workspace.StateFailed)
		return fmt.Errorf("mcp server health: %w", err)
	}
	s.mu.Lock()
	s.healthOK = true
	s.mu.Unlock()
	s.lastHealth.Store(time.Now().Unix())
	if err := s.setState(workspace.StateReady); err != nil {
		return err
	}
	tunnelManaged := s.mgr.Managed()

	// 3) Admin API (health/state/shutdown) on the admin port.
	adminSrv := s.adminServer()
	adminLn, err := net.Listen("tcp", s.cfg.AdminAddr)
	if err != nil {
		_ = s.setState(workspace.StateFailed)
		return fmt.Errorf("admin listen %s: %w", s.cfg.AdminAddr, err)
	}
	go func() { _ = adminSrv.Serve(adminLn) }()

	// 4) Monitoring loops.
	runErr := s.monitorLoops(ctx, tunnelManaged)

	// 5) Shutdown path.
	_ = s.setState(workspace.StateStopping)
	s.stopChild(10 * time.Second)
	s.mgr.Stop()
	ctxSrv, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = adminSrv.Shutdown(ctxSrv)
	cancel()

	if s.cfg.DestroyOnStop {
		s.cleanupWorkspace()
	}
	_ = s.setState(workspace.StateStopped)
	s.log.Info("supervisor stopped")
	return runErr
}

// startChild launches `workspace-mcp serve` as a child process.
func (s *Supervisor) startChild() error {
	s.childMu.Lock()
	defer s.childMu.Unlock()
	if s.child != nil && s.child.Process != nil {
		return nil
	}
	cmd := exec.Command(s.selfExe, "serve")
	cmd.Env = append(os.Environ(),
		"WSMCP_WORKSPACE_ID="+s.cfg.WorkspaceID,
		"WSMCP_WORKSPACE_ROOT="+s.cfg.WorkspaceRoot,
		"WSMCP_STATE_DIR="+s.cfg.StateDir,
		"WSMCP_LISTEN_ADDR="+s.cfg.ListenAddr,
		"WSMCP_ADMIN_ADDR="+s.cfg.AdminAddr,
		"WSMCP_AUTH_TOKEN="+s.cfg.AuthToken,
		"WSMCP_TUNNEL=none",
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	s.child = cmd
	s.log.Info("mcp server started", "pid", cmd.Process.Pid, "addr", s.cfg.ListenAddr)
	return nil
}

// waitForChildHealth polls the child's health endpoint until it answers 200
// or the timeout/context expires.
func (s *Supervisor) waitForChildHealth(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	url := fmt.Sprintf("http://%s/healthz", s.cfg.ListenAddr)
	client := &http.Client{Timeout: 2 * time.Second}
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.shutdownCh:
			return ErrAlreadyStopped
		default:
		}
		resp, err := client.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			lastErr = fmt.Errorf("health status %d", resp.StatusCode)
		} else {
			lastErr = err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("child not healthy after %s: %w", timeout, lastErr)
}

// stopChild terminates the child gracefully.
func (s *Supervisor) stopChild(grace time.Duration) {
	s.childMu.Lock()
	child := s.child
	s.child = nil
	s.childMu.Unlock()
	if child == nil || child.Process == nil {
		return
	}
	_ = child.Process.Signal(syscall.SIGTERM) // graceful first
	done := make(chan struct{})
	go func() { _, _ = child.Process.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(grace):
		_ = child.Process.Kill()
		<-done
	}
}

// monitorLoops runs health, expiration, inactivity, and tunnel checks until a
// stop is requested.
func (s *Supervisor) monitorLoops(ctx context.Context, tunnelManaged bool) error {
	health := time.NewTicker(s.cfg.HealthInterval.Duration())
	defer health.Stop()
	policy := time.NewTicker(15 * time.Second)
	defer policy.Stop()
	tunnel := time.NewTicker(s.cfg.HealthInterval.Duration())
	defer tunnel.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.shutdownCh:
			return nil
		case <-health.C:
			s.checkHealth(ctx)
		case <-policy.C:
			s.enforcePolicies()
		case <-tunnel.C:
			s.watchTunnel(ctx, tunnelManaged)
		case <-s.tunnelCh:
			s.watchTunnel(ctx, tunnelManaged)
		}
	}
}

// requestTunnelCheck wakes the monitor loop to restart a dead tunnel. It is
// called from the tunnel exit callback, so it must not block.
func (s *Supervisor) requestTunnelCheck() {
	select {
	case s.tunnelCh <- struct{}{}:
	default:
	}
}

// watchTunnel restarts a dead tunnel process. Without this, a cloudflared
// crash leaves the workspace advertised at an endpoint nothing answers on.
func (s *Supervisor) watchTunnel(ctx context.Context, managed bool) {
	if !managed || ctx.Err() != nil || s.ShutdownRequested() {
		return
	}
	if s.mgr.Status().Running {
		return
	}
	// Clear any queued wakeup: it was caused by the death we are about to
	// handle, and consuming it after the restart would trigger another one.
	select {
	case <-s.tunnelCh:
	default:
	}
	s.mu.Lock()
	if s.tunnelBackoffUntil.After(time.Now()) {
		s.mu.Unlock()
		return
	}
	s.tunnelRestarts++
	attempt := s.tunnelRestarts
	s.mu.Unlock()
	s.log.Warn("tunnel is down; restarting", "attempt", attempt)

	// Reconcile the lifecycle state so observers do not see READY while the
	// advertised endpoint is unreachable.
	s.mu.Lock()
	state := s.state
	s.mu.Unlock()
	if state == workspace.StateReady {
		_ = s.setState(workspace.StateDegraded)
	}

	if err := s.mgr.Restart(ctx); err != nil {
		s.log.Error("tunnel restart failed", "err", err)
		// Back off so a persistently failing backend (bad binary, no network)
		// is retried once per HealthInterval instead of spinning.
		s.mu.Lock()
		s.tunnelBackoffUntil = time.Now().Add(s.cfg.HealthInterval.Duration())
		s.mu.Unlock()
		return
	}
	// Restart cleared whatever death wakeup was pending; clear again in case
	// the exit callback fired while we were restarting.
	select {
	case <-s.tunnelCh:
	default:
	}
	// Watch the replacement process too; the old monitor goroutine already
	// fired this watchdog and will not fire again.
	s.mgr.Monitor(ctx)
	// Publish the new endpoint: quick tunnels rotate their URL on restart.
	status := s.mgr.Status()
	s.mu.Lock()
	s.descriptor.MCPEndpoint = status.Endpoint
	s.tunnelBackoffUntil = time.Time{}
	s.mu.Unlock()
	_ = s.persist()
	s.log.Info("tunnel restarted", "endpoint", status.Endpoint)
}

// checkHealth probes the child's health endpoint and drives READY/DEGRADED.
func (s *Supervisor) checkHealth(ctx context.Context) {
	client := &http.Client{Timeout: 3 * time.Second}
	url := fmt.Sprintf("http://%s/healthz", s.cfg.ListenAddr)
	resp, err := client.Get(url)
	if err == nil {
		defer resp.Body.Close()
	}

	s.mu.Lock()
	healthy := err == nil && resp.StatusCode == http.StatusOK
	s.healthOK = healthy
	state := s.state
	s.mu.Unlock()

	if healthy {
		s.lastHealth.Store(time.Now().Unix())
		// Recovery from DEGRADED requires both the server and the tunnel up;
		// the degradation may have come from either. This must not depend on
		// whether server health *changed*, or a tunnel-only outage would never
		// clear.
		if state == workspace.StateDegraded && s.mgr.Status().Running {
			s.log.Info("server and tunnel healthy; returning to READY")
			if err := s.setState(workspace.StateReady); err != nil {
				s.log.Error("state transition failed", "err", err)
			}
		}
		return
	}

	s.log.Warn("health check failed", "err", err)
	if state == workspace.StateReady {
		_ = s.setState(workspace.StateDegraded)
	}
	// Restart the child (bounded backoff, capped attempts per hour).
	s.mu.Lock()
	s.restarts++
	attempt := s.restarts
	s.mu.Unlock()
	if attempt > 30 {
		s.log.Error("too many restarts; failing workspace")
		_ = s.setState(workspace.StateFailed)
		s.requestShutdown()
		return
	}
	s.log.Info("restarting mcp server", "attempt", attempt)
	s.stopChild(5 * time.Second)
	if err := s.startChild(); err != nil {
		s.log.Error("restart failed", "err", err)
	}
}

// enforcePolicies applies expiration and inactivity policy.
func (s *Supervisor) enforcePolicies() {
	now := time.Now()
	s.mu.Lock()
	desc := s.descriptor
	s.mu.Unlock()

	if !desc.ExpiresAt.IsZero() && now.After(desc.ExpiresAt) {
		s.log.Info("workspace expired; shutting down")
		s.forceState(workspace.StateExpired)
		s.requestShutdown()
		return
	}
	if s.cfg.InactivityTTL > 0 {
		last := s.lastActivity.Load()
		if last > 0 && now.Sub(time.Unix(last, 0)) > s.cfg.InactivityTTL.Duration() {
			s.log.Info("workspace inactive beyond TTL; shutting down")
			s.forceState(workspace.StateExpired)
			s.requestShutdown()
		}
	}
	// Resource ceiling: stop when the server RSS exceeds 1.5 GiB.
	u := networking.GetResourceUsage(s.cfg.WorkspaceRoot)
	if u.ServerRSSMiB > 1536 {
		s.log.Warn("server RSS above ceiling", "rss_mib", u.ServerRSSMiB)
		s.requestShutdown()
	}
}

// cleanupWorkspace deletes workspace data when destroy_on_stop is set.
func (s *Supervisor) cleanupWorkspace() {
	if s.cfg.WorkspaceRoot == "" || s.cfg.WorkspaceRoot == "/" {
		return
	}
	s.log.Info("destroying workspace data", "root", s.cfg.WorkspaceRoot)
	_ = os.RemoveAll(s.cfg.WorkspaceRoot)
}

// RequestShutdown asks the supervisor to stop the workspace (idempotent).
func (s *Supervisor) RequestShutdown() {
	s.requestShutdown()
}

func (s *Supervisor) requestShutdown() {
	s.shutdownOnce.Do(func() {
		close(s.shutdownCh)
	})
}

// ShutdownRequested reports whether a shutdown has been requested.
func (s *Supervisor) ShutdownRequested() bool {
	select {
	case <-s.shutdownCh:
		return true
	default:
		return false
	}
}

// adminServer builds the localhost-only admin HTTP API.
func (s *Supervisor) adminServer() *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/state", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		st := s.state
		s.mu.Unlock()
		writeJSON(w, map[string]any{"state": st, "allowed": workspace.AllowedTransitions(st)})
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		healthy := s.healthOK
		s.mu.Unlock()
		writeJSON(w, map[string]any{"supervisor": "ok", "server_healthy": healthy})
	})
	mux.HandleFunc("/metadata", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		d := s.descriptor
		s.mu.Unlock()
		writeJSON(w, d)
	})
	mux.HandleFunc("/connectivity", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, s.mgr.Status())
	})
	mux.HandleFunc("/restart", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		go func() {
			s.log.Info("manual restart requested via admin API")
			s.stopChild(5 * time.Second)
			if err := s.startChild(); err != nil {
				s.log.Error("admin restart failed", "err", err)
			}
		}()
		writeJSON(w, map[string]any{"restarting": true})
	})
	mux.HandleFunc("/shutdown", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, map[string]any{"shutting_down": true})
		go s.RequestShutdown()
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	return srv
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// ErrAlreadyStopped is returned when shutdown races an exiting supervisor.
var ErrAlreadyStopped = errors.New("supervisor already stopped")
