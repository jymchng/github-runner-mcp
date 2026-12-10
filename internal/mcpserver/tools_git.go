package mcpserver

// Git tools: thin wrappers around the git CLI executed inside the workspace.

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type gitDirIn struct {
	Dir string `json:"dir,omitempty" jsonschema:"repository directory inside the workspace (default: workspace root)"`
}

type gitOutputOut struct {
	Output string `json:"output"`
}

func (s *Server) handleGitStatus(ctx context.Context, req *mcp.CallToolRequest, in gitDirIn) (*mcp.CallToolResult, gitOutputOut, error) {
	out, err := s.git.Status(ctx, in.Dir)
	if err != nil {
		return toolErr[gitOutputOut](err)
	}
	return nil, gitOutputOut{Output: out}, nil
}

type gitDiffIn struct {
	Dir      string `json:"dir,omitempty" jsonschema:"repository directory"`
	StatOnly bool   `json:"stat_only,omitempty" jsonschema:"return a shortstat summary instead of the full diff"`
}

func (s *Server) handleGitDiff(ctx context.Context, req *mcp.CallToolRequest, in gitDiffIn) (*mcp.CallToolResult, gitOutputOut, error) {
	out, err := s.git.Diff(ctx, in.Dir, in.StatOnly)
	if err != nil {
		return toolErr[gitOutputOut](err)
	}
	return nil, gitOutputOut{Output: out}, nil
}

type gitLogIn struct {
	Dir  string `json:"dir,omitempty" jsonschema:"repository directory"`
	Last int    `json:"last,omitempty" jsonschema:"number of commits to return (default 20, max 200)"`
}

func (s *Server) handleGitLog(ctx context.Context, req *mcp.CallToolRequest, in gitLogIn) (*mcp.CallToolResult, gitOutputOut, error) {
	out, err := s.git.Log(ctx, in.Dir, in.Last)
	if err != nil {
		return toolErr[gitOutputOut](err)
	}
	return nil, gitOutputOut{Output: out}, nil
}

func (s *Server) handleGitBranch(ctx context.Context, req *mcp.CallToolRequest, in gitDirIn) (*mcp.CallToolResult, gitOutputOut, error) {
	out, err := s.git.Branch(ctx, in.Dir)
	if err != nil {
		return toolErr[gitOutputOut](err)
	}
	return nil, gitOutputOut{Output: out}, nil
}

type gitCommitIn struct {
	Message  string `json:"message" jsonschema:"commit message"`
	Dir      string `json:"dir,omitempty" jsonschema:"repository directory"`
	StageAll bool   `json:"stage_all,omitempty" jsonschema:"stage all tracked/added changes before committing (git add -A)"`
}

func (s *Server) handleGitCommit(ctx context.Context, req *mcp.CallToolRequest, in gitCommitIn) (*mcp.CallToolResult, gitOutputOut, error) {
	out, err := s.git.Commit(ctx, in.Dir, in.Message, in.StageAll)
	if err != nil {
		return toolErr[gitOutputOut](err)
	}
	return nil, gitOutputOut{Output: out}, nil
}

func (s *Server) registerGitTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_git_status",
		Description: "Show the working tree status of the workspace repository (porcelain format).",
	}, s.handleGitStatus)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_git_diff",
		Description: "Show the working-tree diff of the workspace repository.",
	}, s.handleGitDiff)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_git_log",
		Description: "Show recent commits of the workspace repository (oneline format).",
	}, s.handleGitLog)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_git_branch",
		Description: "List branches of the workspace repository and mark the current one.",
	}, s.handleGitBranch)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_git_commit",
		Description: "Commit staged changes (optionally stage all changes first).",
	}, s.handleGitCommit)
}
