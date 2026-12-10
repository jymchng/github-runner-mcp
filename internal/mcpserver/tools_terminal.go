package mcpserver

// Terminal / process tools: foreground execution with timeouts plus a bounded
// registry of background processes.

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github-runner-mcp/internal/process"
	"github-runner-mcp/internal/terminal"
)

type executeCommandIn struct {
	Command        string            `json:"command" jsonschema:"program to execute (looked up via PATH); no shell is implied"`
	Args           []string          `json:"args,omitempty" jsonschema:"argument list passed directly to the program"`
	Workdir        string            `json:"workdir,omitempty" jsonschema:"working directory inside the workspace (default: workspace root)"`
	Env            map[string]string `json:"env,omitempty" jsonschema:"additional environment variables for the child process"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty" jsonschema:"kill the command after this many seconds (default from config, capped by max_timeout)"`
}

func (s *Server) handleExecuteCommand(ctx context.Context, req *mcp.CallToolRequest, in executeCommandIn) (*mcp.CallToolResult, terminal.ExecResult, error) {
	res, err := s.term.Execute(ctx, in.Command, in.Args, in.Workdir, in.Env, time.Duration(in.TimeoutSeconds)*time.Second)
	if err != nil {
		return toolErr[terminal.ExecResult](err)
	}
	return nil, *res, nil
}

type startProcessIn struct {
	Command string            `json:"command" jsonschema:"program to launch as a background process"`
	Args    []string          `json:"args,omitempty" jsonschema:"argument list"`
	Workdir string            `json:"workdir,omitempty" jsonschema:"working directory inside the workspace"`
	Env     map[string]string `json:"env,omitempty" jsonschema:"additional environment variables"`
}

type startProcessOut struct {
	ID     int64  `json:"id"`
	PID    int    `json:"pid"`
	Output string `json:"output_hint"`
}

func (s *Server) handleStartProcess(ctx context.Context, req *mcp.CallToolRequest, in startProcessIn) (*mcp.CallToolResult, startProcessOut, error) {
	proc, err := s.term.Start(ctx, in.Command, in.Args, in.Workdir, in.Env)
	if err != nil {
		return toolErr[startProcessOut](err)
	}
	return textResult("started process %d (pid %d)", proc.ID, proc.Runtime()), startProcessOut{
		ID:     proc.ID,
		PID:    proc.Runtime(),
		Output: "use workspace_get_process_output to retrieve captured stdout/stderr",
	}, nil
}

type processIDIn struct {
	ID int64 `json:"id" jsonschema:"process id returned by workspace_start_process"`
}

func (s *Server) handleGetProcess(ctx context.Context, req *mcp.CallToolRequest, in processIDIn) (*mcp.CallToolResult, *process.Proc, error) {
	proc, err := s.term.Get(in.ID)
	if err != nil {
		return toolErr[*process.Proc](err)
	}
	return nil, proc, nil
}

type listProcessesOut struct {
	Processes []*process.Proc `json:"processes"`
	Count     int             `json:"count"`
}

// noArgs is the empty input type for tools without parameters.
type noArgs struct{}

func (s *Server) handleListProcesses(ctx context.Context, req *mcp.CallToolRequest, in noArgs) (*mcp.CallToolResult, listProcessesOut, error) {
	procs := s.term.List()
	return nil, listProcessesOut{Processes: procs, Count: len(procs)}, nil
}

type terminateProcessOut struct {
	Status string `json:"status"`
}

func (s *Server) handleTerminateProcess(ctx context.Context, req *mcp.CallToolRequest, in processIDIn) (*mcp.CallToolResult, terminateProcessOut, error) {
	status, err := s.term.Terminate(in.ID)
	if err != nil {
		return toolErr[terminateProcessOut](err)
	}
	return textResult("process %d: %s", in.ID, status), terminateProcessOut{Status: status}, nil
}

func (s *Server) handleGetProcessOutput(ctx context.Context, req *mcp.CallToolRequest, in processIDIn) (*mcp.CallToolResult, process.Output, error) {
	out, err := s.term.Output(in.ID)
	if err != nil {
		return toolErr[process.Output](err)
	}
	return nil, out, nil
}

func (s *Server) registerTerminalTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_execute_command",
		Description: "Run a program inside the workspace to completion (timeout-bounded, argv-based, no shell). Returns stdout, stderr, exit code.",
	}, s.handleExecuteCommand)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_start_process",
		Description: "Launch a long-running background process tracked by the workspace process registry.",
	}, s.handleStartProcess)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_get_process",
		Description: "Get status, exit code and metadata of a registered background process.",
	}, s.handleGetProcess)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_list_processes",
		Description: "List all registered background processes with their state.",
	}, s.handleListProcesses)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_terminate_process",
		Description: "Terminate a registered background process (SIGTERM, then SIGKILL after grace).",
	}, s.handleTerminateProcess)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_get_process_output",
		Description: "Retrieve captured stdout/stderr of a registered background process (size-capped).",
	}, s.handleGetProcessOutput)
}
