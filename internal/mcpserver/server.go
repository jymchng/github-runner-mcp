// Package mcpserver assembles the workspace MCP server: tool registration,
// Streamable HTTP transport, bearer-token authentication, health endpoint,
// activity tracking, and graceful shutdown.
package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github-runner-mcp/internal/config"
	"github-runner-mcp/internal/filesystem"
	"github-runner-mcp/internal/git"
	"github-runner-mcp/internal/process"
	"github-runner-mcp/internal/security"
	"github-runner-mcp/internal/terminal"
	"github-runner-mcp/internal/workspace"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// version is overridden at build time via -ldflags.
var version = "0.1.0-dev"

// SetVersion allows cmd/ to inject the build version.
func SetVersion(v string) { version = v }

// Server bundles the MCP server and its services.
type Server struct {
	cfg          config.Config
	log          *slog.Logger
	audit        *security.Audit
	guard        *security.FSGuard
	fs           *filesystem.Service
	term         *terminal.Service
	git          *git.Service
	store        *workspace.Store
	mcp          *mcp.Server
	startedAt    time.Time
	lastActivity atomic.Int64  // unix seconds; updated on every /mcp request
	shutdownFn   func()        // invoked by workspace_shutdown
	selfShutdown chan struct{} // receives when standalone shutdown is requested
}

// New assembles the MCP server and registers every workspace tool.
func New(cfg config.Config, log *slog.Logger) (*Server, error) {
	guard, err := security.NewFSGuard(cfg.WorkspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("workspace root: %w", err)
	}
	audit := security.NewAudit(log)
	fsSvc := filesystem.New(guard, cfg.MaxFileSize)
	procReg := process.NewRegistry(cfg.MaxProcesses, cfg.MaxOutputSize)
	termSvc := terminal.New(guard, procReg, cfg.DefaultTimeout.Duration(), cfg.MaxTimeout.Duration(), cfg.MaxOutputSize)
	gitSvc := git.New(termSvc, guard)

	store, err := workspace.NewStore(cfg.StateDir)
	if err != nil {
		return nil, fmt.Errorf("state dir: %w", err)
	}

	s := &Server{
		cfg:          cfg,
		log:          log,
		audit:        audit,
		guard:        guard,
		fs:           fsSvc,
		term:         termSvc,
		git:          gitSvc,
		store:        store,
		startedAt:    time.Now(),
		selfShutdown: make(chan struct{}, 1),
	}

	impl := &mcp.Implementation{Name: "workspace-mcp", Version: version}
	s.mcp = mcp.NewServer(impl, nil)
	s.registerTools()
	return s, nil
}

// MCP returns the underlying SDK server.
func (s *Server) MCP() *mcp.Server { return s.mcp }

// SetShutdownFn wires the shutdown path (supervisor admin call or self-shutdown).
func (s *Server) SetShutdownFn(fn func()) { s.shutdownFn = fn }

// LastActivityUnix returns the unix timestamp of the last MCP request.
func (s *Server) LastActivityUnix() int64 { return s.lastActivity.Load() }

// handler builds the authenticated HTTP handler for /mcp plus /healthz.
func (s *Server) handler() http.Handler {
	opts := &mcp.StreamableHTTPOptions{
		Logger:         s.log,
		SessionTimeout: s.cfg.SessionTimeout.Duration(),
	}
	streamable := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return s.mcp
	}, opts)

	mux := http.NewServeMux()
	mux.Handle("/mcp", security.AuthMiddleware(s.cfg.AuthToken, s.auditWrapper(streamable)))
	mux.HandleFunc("/healthz", s.handleHealth)
	return mux
}

// Handler returns the HTTP handler (authenticated /mcp + /healthz) so that
// embedders and tests can mount it on their own server.
func (s *Server) Handler() http.Handler { return s.handler() }

// auditWrapper records request outcomes without argument payloads.
func (s *Server) auditWrapper(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.lastActivity.Store(time.Now().Unix())
		sw := &statusWriter{ResponseWriter: w, status: 200}
		start := time.Now()
		next.ServeHTTP(sw, r)
		s.audit.Request(r, sw.status, time.Since(start))
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// handleHealth serves the unauthenticated health endpoint. It discloses no
// sensitive data.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	state := workspace.StateProvisioning
	health := "unknown"
	if d, err := s.store.Load(); err == nil {
		state = d.State
		health = d.HealthStatus
	}
	fmt.Fprintf(w, `{"status":"ok","workspace_id":%q,"state":%q,"health":%q,"uptime_seconds":%d,"last_activity":%d}`,
		s.cfg.WorkspaceID, state, health, int64(time.Since(s.startedAt).Seconds()), s.lastActivity.Load())
}

// ListenAndServe runs the HTTP server with graceful shutdown on SIGTERM/SIGINT.
func (s *Server) ListenAndServe(ctx context.Context) error {
	srv := &http.Server{
		Addr:              s.cfg.ListenAddr,
		Handler:           s.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       5 * time.Minute,
		// No global WriteTimeout: SSE streams are long-lived.
	}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	case <-sigs:
	case <-s.selfShutdown:
	}
	s.log.Info("shutting down mcp server")

	s.term.Shutdown() // terminate tracked background processes
	shCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shCtx)
}

// selfShutdown receives a value when workspace_shutdown is invoked without a
// supervisor.
func (s *Server) shutdownSelf() {
	if s.shutdownFn != nil {
		s.shutdownFn()
		return
	}
	select {
	case s.selfShutdown <- struct{}{}:
	default:
	}
}
