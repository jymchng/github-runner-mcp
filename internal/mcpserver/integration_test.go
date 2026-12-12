package mcpserver

// Integration tests: a real MCP client (official SDK, Streamable HTTP) against
// the real server handler, exercising initialization, tool discovery, tool
// invocation, authentication and the process tools.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github-runner-mcp/internal/config"
	"github-runner-mcp/internal/logging"
)

func testConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Defaults()
	cfg.WorkspaceRoot = t.TempDir()
	cfg.StateDir = t.TempDir()
	cfg.AuthToken = strings.Repeat("t", 32)
	cfg.Tunnel = config.TunnelNone
	cfg.ExpiresAfter = config.Duration(time.Hour)
	return cfg
}

func newTestServer(t *testing.T, cfg config.Config) (*httptest.Server, *Server) {
	t.Helper()
	log, closer, err := logging.New("", "error")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closer.Close() })

	srv, err := New(cfg, log)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.handler())
	t.Cleanup(ts.Close)
	return ts, srv
}

func connectClient(t *testing.T, ts *httptest.Server, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "1.0.0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint: ts.URL + "/mcp",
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

// tokenTransport injects the bearer token into every outgoing request.
type tokenTransport struct {
	next  http.RoundTripper
	token string
}

func (t tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r2 := r.Clone(r.Context())
	r2.Header.Set("Authorization", "Bearer "+t.token)
	return t.next.RoundTrip(r2)
}

func TestAllToolsRegistered(t *testing.T) {
	cfg := testConfig(t)
	ts, _ := newTestServer(t, cfg)
	session := connectClient(t, ts, cfg.AuthToken)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	got := map[string]bool{}
	for _, tool := range res.Tools {
		got[tool.Name] = true
	}
	want := []string{
		"workspace_list_files", "workspace_read_file", "workspace_write_file",
		"workspace_delete_file", "workspace_create_directory", "workspace_search_files",
		"workspace_get_file_info",
		"workspace_execute_command", "workspace_start_process", "workspace_get_process",
		"workspace_list_processes", "workspace_terminate_process", "workspace_get_process_output",
		"workspace_git_status", "workspace_git_diff", "workspace_git_log",
		"workspace_git_branch", "workspace_git_commit",
		"workspace_get_environment", "workspace_get_system_info", "workspace_get_ip_addresses",
		"workspace_get_resource_usage",
		"workspace_get_status", "workspace_get_metadata", "workspace_health_check",
		"workspace_shutdown",
	}
	if len(got) != len(want) {
		t.Fatalf("registered %d tools, want %d (got %v)", len(got), len(want), got)
	}
	for _, name := range want {
		if !got[name] {
			t.Fatalf("tool %s not registered", name)
		}
	}
}

func TestInitializeAndHealth(t *testing.T) {
	cfg := testConfig(t)
	ts, srv := newTestServer(t, cfg)
	session := connectClient(t, ts, cfg.AuthToken)

	init := session.InitializeResult()
	if init == nil {
		t.Fatal("no initialize result")
	}
	if init.ServerInfo.Name != "workspace-mcp" {
		t.Fatalf("server name %q", init.ServerInfo.Name)
	}

	// Health endpoint must respond without auth.
	resp, err := ts.Client().Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("healthz status %d", resp.StatusCode)
	}
	if srv.LastActivityUnix() == 0 {
		t.Fatal("last activity should be recorded after MCP requests")
	}
}

func TestAuthRequired(t *testing.T) {
	cfg := testConfig(t)
	ts, _ := newTestServer(t, cfg)

	resp, err := ts.Client().Get(ts.URL + "/mcp")
	if err != nil {
		t.Fatalf("GET /mcp: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("unauthenticated request: want 401, got %d", resp.StatusCode)
	}
}

func TestCallToolExecuteCommand(t *testing.T) {
	cfg := testConfig(t)
	ts, _ := newTestServer(t, cfg)
	session := connectClient(t, ts, cfg.AuthToken)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "workspace_execute_command",
		Arguments: map[string]any{
			"command": "echo",
			"args":    []any{"integration-ok"},
		},
	})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if res.IsError {
		t.Fatalf("tool error: %v", res.Content)
	}
	var stdout string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			stdout += tc.Text
		}
	}
	if !strings.Contains(stdout, "integration-ok") {
		t.Fatalf("stdout missing marker: %q", stdout)
	}
	if res.StructuredContent == nil {
		t.Fatal("expected structured content for execute_command")
	}
}

func TestCallToolFileLifecycle(t *testing.T) {
	cfg := testConfig(t)
	ts, _ := newTestServer(t, cfg)
	session := connectClient(t, ts, cfg.AuthToken)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	call := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return res
	}

	if res := call("workspace_write_file", map[string]any{
		"path": "docs/notes.md", "content": "# notes\nfrom agent\n",
	}); res.IsError {
		t.Fatalf("write failed: %v", res.Content)
	}
	readRes := call("workspace_read_file", map[string]any{"path": "docs/notes.md"})
	if readRes.IsError {
		t.Fatalf("read failed: %v", readRes.Content)
	}
	if readRes.StructuredContent == nil {
		t.Fatal("read should return structured content")
	}

	if res := call("workspace_search_files", map[string]any{"pattern": "*.md"}); res.IsError {
		t.Fatalf("search failed: %v", res.Content)
	}
	if res := call("workspace_delete_file", map[string]any{"path": "docs/notes.md"}); res.IsError {
		t.Fatalf("delete failed: %v", res.Content)
	}
	// Path traversal must surface as a tool error, not a protocol error.
	if res := call("workspace_read_file", map[string]any{"path": "../../etc/passwd"}); !res.IsError {
		t.Fatal("path traversal must be rejected as tool error")
	}
}

func TestCallToolLongRunningProcess(t *testing.T) {
	cfg := testConfig(t)
	ts, _ := newTestServer(t, cfg)
	session := connectClient(t, ts, cfg.AuthToken)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	startRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "workspace_start_process",
		Arguments: map[string]any{
			"command": "sh",
			"args":    []any{"-c", "for i in 1 2 3; do echo tick-$i; sleep 0.3; done; echo done-marker"},
		},
	})
	if err != nil || startRes.IsError {
		t.Fatalf("start process: err=%v isError=%v", err, startRes.IsError)
	}
	procID, ok := extractField[int64](startRes.StructuredContent, "id")
	if !ok {
		t.Fatalf("no process id in %+v", startRes.StructuredContent)
	}

	// Poll output until the done marker appears.
	deadline := time.Now().Add(15 * time.Second)
	var combined string
	for time.Now().Before(deadline) {
		outRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "workspace_get_process_output",
			Arguments: map[string]any{"id": procID},
		})
		if err == nil && !outRes.IsError {
			combined += structuredToString(outRes.StructuredContent)
			if strings.Contains(combined, "done-marker") {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(combined, "tick-3") {
		t.Fatalf("output missing ticks: %q", combined)
	}

	// Terminate (process likely already exited; tool must still succeed).
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "workspace_terminate_process",
		Arguments: map[string]any{"id": procID},
	}); err != nil {
		t.Fatalf("terminate: %v", err)
	}

	// Registry listing must reflect the process.
	listRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "workspace_list_processes", Arguments: map[string]any{},
	})
	if err != nil || listRes.IsError {
		t.Fatalf("list processes: err=%v isError=%v", err, listRes.IsError)
	}
}

func TestCallToolSecretEnvRefused(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "super-secret-value")
	cfg := testConfig(t)
	ts, _ := newTestServer(t, cfg)
	session := connectClient(t, ts, cfg.AuthToken)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "workspace_get_environment",
		Arguments: map[string]any{"names": []any{"GITHUB_TOKEN"}},
	})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if !res.IsError {
		t.Fatal("reading GITHUB_TOKEN must be refused")
	}
}

func TestCallToolShutdown(t *testing.T) {
	cfg := testConfig(t)
	ts, srv := newTestServer(t, cfg)
	session := connectClient(t, ts, cfg.AuthToken)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "workspace_shutdown",
		Arguments: map[string]any{"reason": "integration test"},
	})
	if err != nil || res.IsError {
		t.Fatalf("shutdown: err=%v isError=%v", err, res.IsError)
	}
	select {
	case <-srv.selfShutdown:
	case <-time.After(2 * time.Second):
		t.Fatal("self shutdown channel not signaled")
	}
}

// --- helpers -------------------------------------------------------------

func extractField[T any](v any, key string) (T, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		var zero T
		return zero, false
	}
	raw, ok := m[key]
	if !ok {
		var zero T
		return zero, false
	}
	if typed, ok := raw.(T); ok {
		return typed, true
	}
	// Numbers may arrive as int, int64, float64 or json.Number depending on
	// the decoding path.
	var zero T
	if f, isF := raw.(float64); isF {
		switch any(zero).(type) {
		case int64:
			return any(int64(f)).(T), true
		case int:
			return any(int(f)).(T), true
		}
	}
	if f, isF := raw.(int); isF {
		switch any(zero).(type) {
		case int64:
			return any(int64(f)).(T), true
		}
	}
	if n, isN := raw.(json.Number); isN {
		if i, err := n.Int64(); err == nil {
			switch any(zero).(type) {
			case int64:
				return any(i).(T), true
			case int:
				return any(int(i)).(T), true
			}
		}
	}
	return zero, false
}

func structuredToString(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return fmt.Sprint(v)
	}
	var sb strings.Builder
	for _, k := range []string{"stdout", "stderr"} {
		if s, ok := m[k].(string); ok {
			sb.WriteString(s)
		}
	}
	return sb.String()
}
