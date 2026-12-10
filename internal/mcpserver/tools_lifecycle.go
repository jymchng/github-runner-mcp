package mcpserver

// Lifecycle tools: workspace status, metadata, health, shutdown.

import (
	"context"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github-runner-mcp/internal/workspace"
)

type statusOut struct {
	State         workspace.State `json:"state"`
	Health        string          `json:"health"`
	UptimeSeconds int64           `json:"uptime_seconds"`
	LastActivity  int64           `json:"last_activity"`
}

func (s *Server) handleGetStatus(ctx context.Context, req *mcp.CallToolRequest, in noArgs) (*mcp.CallToolResult, statusOut, error) {
	d := s.workspaceDescriptor()
	return nil, statusOut{
		State:         d.State,
		Health:        d.HealthStatus,
		UptimeSeconds: int64(time.Since(s.startedAt).Seconds()),
		LastActivity:  s.lastActivity.Load(),
	}, nil
}

func (s *Server) handleGetMetadata(ctx context.Context, req *mcp.CallToolRequest, in noArgs) (*mcp.CallToolResult, workspace.Descriptor, error) {
	d := s.workspaceDescriptor()
	if d.MCPLocalAddr == "" {
		d.MCPLocalAddr = s.cfg.ListenAddr
	}
	return nil, d, nil
}

type healthOut struct {
	OK            bool   `json:"ok"`
	Detail        string `json:"detail"`
	RootWritable  bool   `json:"root_writable"`
	UptimeSeconds int64  `json:"uptime_seconds"`
}

func (s *Server) handleHealthCheck(ctx context.Context, req *mcp.CallToolRequest, in noArgs) (*mcp.CallToolResult, healthOut, error) {
	out := healthOut{
		OK:            true,
		UptimeSeconds: int64(time.Since(s.startedAt).Seconds()),
	}
	probe := fmt.Sprintf("%s/.healthcheck-probe-%d", s.guard.Root(), time.Now().UnixNano())
	if err := writeFileProbe(probe); err != nil {
		out.OK = false
		out.Detail = "workspace root not writable: " + err.Error()
	} else {
		out.RootWritable = true
		out.Detail = "workspace root writable; server responding"
	}
	return nil, out, nil
}

type shutdownIn struct {
	Reason string `json:"reason,omitempty" jsonschema:"operator-provided reason recorded in the audit log"`
}

type shutdownOut struct {
	Requested bool   `json:"requested"`
	Note      string `json:"note"`
}

func (s *Server) handleShutdown(ctx context.Context, req *mcp.CallToolRequest, in shutdownIn) (*mcp.CallToolResult, shutdownOut, error) {
	s.audit.Event("workspace_shutdown", s.cfg.WorkspaceID, in.Reason)
	s.shutdownSelf()
	return textResult("shutdown requested for workspace %s", s.cfg.WorkspaceID), shutdownOut{
		Requested: true,
		Note:      "the supervisor (or the standalone server) is shutting down the workspace gracefully",
	}, nil
}

func (s *Server) registerLifecycleTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_get_status",
		Description: "Workspace lifecycle state, health and uptime.",
	}, s.handleGetStatus)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_get_metadata",
		Description: "Workspace descriptor: identity, runner facts, IPs, MCP endpoint (no secrets).",
	}, s.handleGetMetadata)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_health_check",
		Description: "Verify the server is responding and the workspace root is writable.",
	}, s.handleHealthCheck)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_shutdown",
		Description: "Request a graceful workspace shutdown (stops tracked processes, then the server).",
	}, s.handleShutdown)
}
