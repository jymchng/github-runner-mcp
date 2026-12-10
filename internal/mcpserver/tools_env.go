package mcpserver

// Environment tools: safe system inspection. Secret-shaped environment
// variables are never returned.

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github-runner-mcp/internal/networking"
	"github-runner-mcp/internal/security"
	"github-runner-mcp/internal/workspace"
)

// safeEnvKeys are returned by workspace_get_environment by default.
var safeEnvKeys = []string{
	"PATH", "HOME", "USER", "SHELL", "LANG", "TERM",
	"GITHUB_ACTIONS", "GITHUB_WORKSPACE", "GITHUB_REPOSITORY",
	"RUNNER_NAME", "RUNNER_OS", "RUNNER_ARCH",
}

// secretLike reports whether a variable name looks like a secret.
func secretLike(name string) bool {
	upper := strings.ToUpper(name)
	for _, marker := range []string{"TOKEN", "SECRET", "PASSWORD", "KEY", "CREDENTIAL"} {
		if strings.Contains(upper, marker) {
			return true
		}
	}
	return false
}

type getEnvIn struct {
	Names []string `json:"names,omitempty" jsonschema:"specific variable names to read (secret-shaped names are refused)"`
}

type getEnvOut struct {
	Values map[string]string `json:"values"`
	Note   string            `json:"note"`
}

func (s *Server) handleGetEnvironment(ctx context.Context, req *mcp.CallToolRequest, in getEnvIn) (*mcp.CallToolResult, getEnvOut, error) {
	out := map[string]string{}
	if len(in.Names) == 0 {
		for _, k := range safeEnvKeys {
			if v := os.Getenv(k); v != "" {
				out[k] = v
			}
		}
		return nil, getEnvOut{Values: out, Note: "default allowlist; pass names to read specific variables (secret-shaped names are refused)"}, nil
	}
	for _, name := range in.Names {
		if secretLike(name) {
			return toolErr[getEnvOut](fmt.Errorf("refusing to read secret-shaped environment variable %q", name))
		}
		if v := os.Getenv(name); v != "" {
			out[name] = v
		}
	}
	return nil, getEnvOut{Values: out, Note: "requested variables (missing ones omitted)"}, nil
}

func (s *Server) handleGetSystemInfo(ctx context.Context, req *mcp.CallToolRequest, in noArgs) (*mcp.CallToolResult, networking.SystemInfo, error) {
	return nil, networking.GetSystemInfo(), nil
}

type ipAddressesOut struct {
	PrivateIPv4 []string `json:"private_ipv4"`
	PrivateIPv6 []string `json:"private_ipv6"`
	PublicIPv4  string   `json:"public_ipv4,omitempty"`
	PublicIPv6  string   `json:"public_ipv6,omitempty"`
	InboundNote string   `json:"inbound_note"`
}

func (s *Server) handleGetIPAddresses(ctx context.Context, req *mcp.CallToolRequest, in noArgs) (*mcp.CallToolResult, ipAddressesOut, error) {
	groups := networking.PrivateAddresses()
	note := "these are the machine's own addresses; on GitHub-hosted runners they are NOT reachable for inbound connections - use the tunnel endpoint from workspace_get_metadata instead"
	return nil, ipAddressesOut{
		PrivateIPv4: groups.PrivateIPv4,
		PrivateIPv6: groups.PrivateIPv6,
		PublicIPv4:  groups.PublicIPv4,
		PublicIPv6:  groups.PublicIPv6,
		InboundNote: note,
	}, nil
}

func (s *Server) handleGetResourceUsage(ctx context.Context, req *mcp.CallToolRequest, in noArgs) (*mcp.CallToolResult, networking.ResourceUsage, error) {
	return nil, networking.GetResourceUsage(s.guard.Root()), nil
}

func (s *Server) registerEnvironmentTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_get_environment",
		Description: "Read environment variables. Default: safe allowlist. Secret-shaped names (TOKEN/SECRET/KEY/...) are refused.",
	}, s.handleGetEnvironment)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_get_system_info",
		Description: "Operating system, architecture, hostname, Go version and CPU facts of the runner.",
	}, s.handleGetSystemInfo)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_get_ip_addresses",
		Description: "Private and public IP addresses of the runner, with an explicit inbound-reachability note.",
	}, s.handleGetIPAddresses)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_get_resource_usage",
		Description: "Server RSS, host memory, workspace disk usage and goroutine count.",
	}, s.handleGetResourceUsage)
}

// workspaceDescriptor loads the descriptor written by the supervisor (best
// effort; standalone serve without supervisor returns a minimal descriptor).
func (s *Server) workspaceDescriptor() workspace.Descriptor {
	d, err := s.store.Load()
	if err != nil {
		return workspace.Descriptor{
			WorkspaceID:  s.cfg.WorkspaceID,
			RunnerType:   string(s.cfg.RunnerType),
			State:        workspace.StateInitializing,
			HealthStatus: "unknown",
			MCPLocalAddr: s.cfg.ListenAddr,
		}
	}
	return d
}

var _ = security.Sanitize // keep sanitizer referenced from this package
