// Package e2e contains the end-to-end tests. They exercise the complete
// workflow: a real MCP client connects over TCP to the real server, performs
// the full agent tool surface, and shuts the workspace down. A second test
// runs the real supervisor, which spawns the real `workspace-mcp serve`
// binary as a child, health-checks it, and shuts it down through the admin
// API.
//
// Run with: go test -tags=e2e ./tests/e2e/
package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github-runner-mcp/internal/config"
	"github-runner-mcp/internal/logging"
	"github-runner-mcp/internal/mcpserver"
	"github-runner-mcp/internal/supervisor"
	"github-runner-mcp/internal/workspace"
)

// TestMain builds the real binary once for the supervisor e2e test.
var builtBinary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "ws-mcp-e2e")
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e setup:", err)
		os.Exit(1)
	}
	builtBinary = filepath.Join(dir, "workspace-mcp")
	build := exec.Command("go", "build", "-o", builtBinary, "github-runner-mcp/cmd/workspace-mcp")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e build failed: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func uniquePort(base int) int {
	return base + int(time.Now().UnixNano()%4000)
}

func e2eConfig(t *testing.T) (config.Config, int) {
	t.Helper()
	port := uniquePort(18000)
	cfg := config.Defaults()
	cfg.WorkspaceRoot = t.TempDir()
	cfg.StateDir = t.TempDir()
	cfg.AuthToken = strings.Repeat("e", 32)
	cfg.ListenAddr = fmt.Sprintf("127.0.0.1:%d", port)
	cfg.AdminAddr = fmt.Sprintf("127.0.0.1:%d", port+1)
	cfg.Tunnel = config.TunnelNone
	cfg.ExpiresAfter = config.Duration(time.Hour)
	return cfg, port
}

func connect(t *testing.T, addr string, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "e2e-agent", Version: "1.0.0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint: "http://" + addr + "/mcp",
		HTTPClient: &http.Client{
			Transport: tokenTransport{next: http.DefaultTransport, token: token},
			Timeout:   60 * time.Second,
		},
		DisableStandaloneSSE: true,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

type tokenTransport struct {
	next  http.RoundTripper
	token string
}

func (t tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r2 := r.Clone(r.Context())
	r2.Header.Set("Authorization", "Bearer "+t.token)
	return t.next.RoundTrip(r2)
}

func call(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res
}

func assertNotError(t *testing.T, res *mcp.CallToolResult, what string) {
	t.Helper()
	if res.IsError {
		t.Fatalf("%s failed: %v", what, res.Content)
	}
}

func TestE2E_AgentWorkflow(t *testing.T) {
	cfg, _ := e2eConfig(t)
	log, closer, err := logging.New("", "error")
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()

	srv, err := mcpserver.New(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	// ListenAndServe owns the socket for cfg.ListenAddr and exits gracefully
	// when the shutdown tool fires.
	runErr := make(chan error, 1)
	go func() { runErr <- srv.ListenAndServe(context.Background()) }()
	waitForPort(t, cfg.ListenAddr)

	session := connect(t, cfg.ListenAddr, cfg.AuthToken)

	// 1. Health check.
	res := call(t, session, "workspace_health_check", map[string]any{})
	assertNotError(t, res, "health_check")

	// 2. Create a file like an agent would.
	res = call(t, session, "workspace_write_file", map[string]any{
		"path":    "src/app.py",
		"content": "print('hello from the coding agent')\n",
	})
	assertNotError(t, res, "write_file")

	// 3. Execute a command over the file (proves terminal + filesystem union).
	res = call(t, session, "workspace_execute_command", map[string]any{
		"command": "cat",
		"args":    []any{"src/app.py"},
	})
	assertNotError(t, res, "execute cat")
	if sc, ok := res.StructuredContent.(map[string]any); ok {
		if stdout, _ := sc["stdout"].(string); !strings.Contains(stdout, "hello from the coding agent") {
			t.Fatalf("cat output: %+v", sc["stdout"])
		}
	} else {
		t.Fatalf("unexpected structured content: %v", res.StructuredContent)
	}

	// 4. Long-running process: start, observe output, terminate.
	res = call(t, session, "workspace_start_process", map[string]any{
		"command": "sh",
		"args":    []any{"-c", "for i in 1 2 3 4 5; do echo beat-$i; sleep 0.2; done; echo finished-marker"},
	})
	assertNotError(t, res, "start_process")
	var procID int64
	if sc, ok := res.StructuredContent.(map[string]any); ok {
		switch id := sc["id"].(type) {
		case float64:
			procID = int64(id)
		case int64:
			procID = id
		case json.Number:
			procID, _ = id.Int64()
		}
	}
	if procID == 0 {
		t.Fatalf("no process id: %v", res.StructuredContent)
	}

	deadline := time.Now().Add(20 * time.Second)
	sawMarker := false
	for time.Now().Before(deadline) && !sawMarker {
		out := call(t, session, "workspace_get_process_output", map[string]any{"id": procID})
		assertNotError(t, out, "get_process_output")
		if sc, ok := out.StructuredContent.(map[string]any); ok {
			combined := fmt.Sprint(sc["stdout"]) + fmt.Sprint(sc["stderr"])
			if strings.Contains(combined, "beat-3") && strings.Contains(combined, "finished-marker") {
				sawMarker = true
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !sawMarker {
		t.Fatal("long-running process output never completed")
	}
	res = call(t, session, "workspace_terminate_process", map[string]any{"id": procID})
	assertNotError(t, res, "terminate_process")

	// 5. Git flow (skipped when git is unavailable).
	if _, err := exec.LookPath("git"); err == nil {
		res = call(t, session, "workspace_execute_command", map[string]any{
			"command": "git", "args": []any{"init", "-q", "."},
			"workdir": ".",
		})
		assertNotError(t, res, "git init")
		res = call(t, session, "workspace_execute_command", map[string]any{
			"command": "git", "args": []any{"config", "user.email", "agent@example.com"},
		})
		assertNotError(t, res, "git config")
		res = call(t, session, "workspace_execute_command", map[string]any{
			"command": "git", "args": []any{"config", "user.name", "Agent"},
		})
		assertNotError(t, res, "git config name")
		res = call(t, session, "workspace_git_status", map[string]any{})
		assertNotError(t, res, "git_status")
		res = call(t, session, "workspace_git_commit", map[string]any{
			"message": "initial workspace state", "stage_all": true,
		})
		assertNotError(t, res, "git_commit")
		res = call(t, session, "workspace_git_log", map[string]any{"last": 5})
		assertNotError(t, res, "git_log")
	} else {
		t.Log("git not available; skipping git tool assertions")
	}

	// 6. System inspection tools.
	assertNotError(t, call(t, session, "workspace_get_system_info", map[string]any{}), "system_info")
	assertNotError(t, call(t, session, "workspace_get_ip_addresses", map[string]any{}), "ip_addresses")
	assertNotError(t, call(t, session, "workspace_get_resource_usage", map[string]any{}), "resource_usage")
	assertNotError(t, call(t, session, "workspace_get_environment", map[string]any{}), "get_environment")

	// 7. Status + metadata.
	res = call(t, session, "workspace_get_metadata", map[string]any{})
	assertNotError(t, res, "get_metadata")

	// 8. Shutdown: the tool must trigger a graceful server exit.
	res = call(t, session, "workspace_shutdown", map[string]any{"reason": "e2e complete"})
	assertNotError(t, res, "shutdown")

	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("server exited with error: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("server did not shut down after workspace_shutdown")
	}
}

func TestE2E_SupervisorLifecycle(t *testing.T) {
	cfg, _ := e2eConfig(t)
	log, closer, err := logging.New("", "error")
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()

	store, err := workspace.NewStore(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sup := supervisor.New(cfg, log, store, builtBinary)
	supErr := make(chan error, 1)
	go func() { supErr <- sup.Run(ctx) }()

	// Wait until the workspace reaches READY.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		d, err := store.Load()
		if err == nil && d.State == workspace.StateReady {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	d, err := store.Load()
	if err != nil {
		t.Fatalf("state load: %v", err)
	}
	if d.State != workspace.StateReady {
		t.Fatalf("workspace not READY: %s", d.State)
	}
	if d.MCPEndpoint == "" {
		t.Fatal("descriptor missing MCP endpoint")
	}

	// The server must be healthy via the child's health endpoint.
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + cfg.ListenAddr + "/healthz")
	if err != nil {
		t.Fatalf("child healthz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("child healthz status %d", resp.StatusCode)
	}

	// A real MCP client connects through the supervisor-managed server.
	session := connect(t, cfg.ListenAddr, cfg.AuthToken)
	res := call(t, session, "workspace_execute_command", map[string]any{
		"command": "echo", "args": []any{"supervised"},
	})
	assertNotError(t, res, "execute under supervisor")

	// Admin API shutdown -> supervisor exits cleanly with STOPPED state.
	adminResp, err := client.Post("http://"+cfg.AdminAddr+"/shutdown", "application/json", nil)
	if err != nil {
		t.Fatalf("admin shutdown: %v", err)
	}
	adminResp.Body.Close()

	select {
	case err := <-supErr:
		if err != nil {
			t.Fatalf("supervisor error: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("supervisor did not exit after admin shutdown")
	}

	final, err := store.Load()
	if err != nil {
		t.Fatalf("final state load: %v", err)
	}
	if final.State != workspace.StateStopped {
		t.Fatalf("final state %s, want STOPPED", final.State)
	}
}

// waitForPort blocks until the TCP endpoint accepts connections.
func waitForPort(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("port %s never became reachable", addr)
}
