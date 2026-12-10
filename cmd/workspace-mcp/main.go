// Command workspace-mcp is the entrypoint of the workspace MCP server and its
// supervisor.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github-runner-mcp/internal/config"
	"github-runner-mcp/internal/logging"
	"github-runner-mcp/internal/mcpserver"
	"github-runner-mcp/internal/supervisor"
	"github-runner-mcp/internal/workspace"
)

// version is injected at build time.
var version = "dev"

const usage = `workspace-mcp - expose a GitHub Actions runner (or any Linux host)
as a remotely accessible coding workspace via MCP over Streamable HTTP.

Usage:
  workspace-mcp serve                    run the MCP HTTP server (foreground)
  workspace-mcp supervisor               run the workspace supervisor (owns serve)
  workspace-mcp describe                 print the workspace descriptor (no secrets)
  workspace-mcp version                  print the version

Configuration: a JSON config file (passed via --config) plus WSMCP_* environment
variables. See docs/deployment.md for the full reference.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd := os.Args[1]
	switch cmd {
	case "serve":
		runServe()
	case "supervisor":
		runSupervisor()
	case "describe":
		runDescribe()
	case "version":
		fmt.Printf("workspace-mcp %s\n", version)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
}

// loadConfig resolves --config (env WSMCP_CONFIG as fallback) and injects the
// version into the server package.
func loadConfig() (config.Config, *slog.Logger, func(), error) {
	mcpserver.SetVersion(version)

	fs := flag.NewFlagSet("workspace-mcp", flag.ContinueOnError)
	configPath := fs.String("config", os.Getenv("WSMCP_CONFIG"), "path to JSON config file")
	fs.Parse(os.Args[2:])

	cfg, err := config.Load(*configPath)
	if err != nil {
		return cfg, nil, nil, err
	}
	log, closer, err := logging.New(cfg.LogFile, cfg.LogLevel)
	if err != nil {
		return cfg, nil, nil, err
	}
	return cfg, log, func() { _ = closer.Close() }, nil
}

func runServe() {
	cfg, log, closer, err := loadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
	defer closer()

	srv, err := mcpserver.New(cfg, log)
	if err != nil {
		log.Error("failed to build server", "err", err)
		os.Exit(1)
	}
	log.Info("workspace mcp server starting",
		"version", version,
		"workspace_id", cfg.WorkspaceID,
		"listen", cfg.ListenAddr,
		"root", cfg.WorkspaceRoot,
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.ListenAndServe(ctx); err != nil {
		log.Error("server exited with error", "err", err)
		os.Exit(1)
	}
	log.Info("workspace mcp server stopped")
}

func runSupervisor() {
	cfg, log, closer, err := loadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
	defer closer()

	store, err := workspace.NewStore(cfg.StateDir)
	if err != nil {
		log.Error("failed to create state store", "err", err)
		os.Exit(1)
	}

	self, err := os.Executable()
	if err != nil {
		self = "workspace-mcp"
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigCh
		log.Info("supervisor received signal; shutting down")
		cancel()
	}()

	sup := supervisor.New(cfg, log, store, self)
	log.Info("workspace supervisor starting",
		"version", version,
		"workspace_id", cfg.WorkspaceID,
		"tunnel", cfg.Tunnel,
		"admin", cfg.AdminAddr,
	)
	if err := sup.Run(ctx); err != nil {
		log.Error("supervisor exited with error", "err", err)
		os.Exit(1)
	}
}

func runDescribe() {
	cfg, _, closer, err := loadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
	defer closer()

	store, err := workspace.NewStore(cfg.StateDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
	d, err := store.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "no workspace descriptor found; run the supervisor first")
		os.Exit(1)
	}
	out, _ := json.MarshalIndent(d, "", "  ")
	fmt.Println(string(out))
}
