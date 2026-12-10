// Package terminal implements bounded command execution on top of the process
// registry, with workdir confinement and timeouts.
package terminal

import (
	"context"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"strings"
	"time"

	"github-runner-mcp/internal/process"
	"github-runner-mcp/internal/security"
)

// ExecResult is the outcome of a bounded foreground command.
type ExecResult struct {
	Stdout     string   `json:"stdout"`
	Stderr     string   `json:"stderr"`
	ExitCode   int      `json:"exit_code"`
	DurationMS int64    `json:"duration_ms"`
	TimedOut   bool     `json:"timed_out"`
	Command    string   `json:"command"`
	Args       []string `json:"args,omitempty"`
	Workdir    string   `json:"workdir"`
}

// Service executes commands confined to the workspace.
type Service struct {
	guard          *security.FSGuard
	registry       *process.Registry
	defaultTimeout time.Duration
	maxTimeout     time.Duration
	maxOutput      int64
}

// New builds a terminal Service.
func New(guard *security.FSGuard, reg *process.Registry, defaultTimeout, maxTimeout time.Duration, maxOutput int64) *Service {
	return &Service{
		guard:          guard,
		registry:       reg,
		defaultTimeout: defaultTimeout,
		maxTimeout:     maxTimeout,
		maxOutput:      maxOutput,
	}
}

// Registry exposes the underlying process registry (for the process tools).
func (s *Service) Registry() *process.Registry { return s.registry }

// resolveWorkdir validates the requested working directory ("" means root).
func (s *Service) resolveWorkdir(workdir string) (string, string, error) {
	if workdir == "" {
		return s.guard.Root(), s.guard.Root(), nil
	}
	resolved, err := s.guard.ResolveExisting(workdir)
	if err != nil {
		return "", "", fmt.Errorf("workdir: %w", err)
	}
	if info, statErr := os.Stat(resolved); statErr != nil || !info.IsDir() {
		return "", "", fmt.Errorf("workdir %q is not a directory", workdir)
	}
	return resolved, s.guard.Root(), nil
}

// buildEnv builds the child environment: the parent environment is passed
// through, with the caller-supplied variables appended last (they win).
func buildEnv(overrides map[string]string) []string {
	env := os.Environ()
	for k, v := range overrides {
		env = append(env, k+"="+v)
	}
	return env
}

// Execute runs a command to completion under a timeout. The binary is resolved
// via PATH inside the child; arguments are passed directly (no shell), which
// removes injection-by-construction. Agents that want a shell invoke `sh` with
// `-c` explicitly.
func (s *Service) Execute(ctx context.Context, command string, args []string, workdir string, env map[string]string, timeout time.Duration) (*ExecResult, error) {
	if strings.TrimSpace(command) == "" {
		return nil, errors.New("command must not be empty")
	}
	resolvedDir, displayDir, err := s.resolveWorkdir(workdir)
	if err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = s.defaultTimeout
	}
	if timeout > s.maxTimeout {
		timeout = s.maxTimeout
	}

	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := osexec.CommandContext(cctx, command, args...)
	cmd.Dir = resolvedDir
	cmd.Env = buildEnv(env)

	var stdout, stderr limitedBuf
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	start := time.Now()
	err = cmd.Run()
	dur := time.Since(start)

	res := &ExecResult{
		Stdout:     stdout.cap(s.maxOutput),
		Stderr:     stderr.cap(s.maxOutput),
		DurationMS: dur.Milliseconds(),
		Command:    command,
		Args:       args,
		Workdir:    displayDir,
		TimedOut:   errors.Is(cctx.Err(), context.DeadlineExceeded),
	}
	if err == nil {
		res.ExitCode = 0
		return res, nil
	}
	var ee *osexec.ExitError
	if errors.As(err, &ee) {
		res.ExitCode = ee.ExitCode()
		return res, nil
	}
	if res.TimedOut {
		// process killed by timeout; report as timeout with -1
		res.ExitCode = -1
		return res, nil
	}
	return nil, fmt.Errorf("execute %s: %w", command, err)
}

// Start launches a background process through the registry.
func (s *Service) Start(ctx context.Context, command string, args []string, workdir string, env map[string]string) (*process.Proc, error) {
	if strings.TrimSpace(command) == "" {
		return nil, errors.New("command must not be empty")
	}
	resolvedDir, _, err := s.resolveWorkdir(workdir)
	if err != nil {
		return nil, err
	}
	return s.registry.Start(ctx, command, args, resolvedDir, buildEnv(env))
}

// Get / List / Terminate / Output delegate to the registry.
func (s *Service) Get(id int64) (*process.Proc, error)     { return s.registry.Get(id) }
func (s *Service) List() []*process.Proc                   { return s.registry.List() }
func (s *Service) Output(id int64) (process.Output, error) { return s.registry.Output(id) }

func (s *Service) Terminate(id int64) (string, error) {
	return s.registry.Terminate(id, process.DefaultTerminateGrace)
}

// Shutdown stops all tracked processes with a short grace period.
func (s *Service) Shutdown() { s.registry.StopAll(process.DefaultTerminateGrace) }

// limitedBuf caps in-memory capture for foreground commands.
type limitedBuf struct {
	data []byte
}

func (b *limitedBuf) Write(p []byte) (int, error) {
	b.data = append(b.data, p...)
	return len(p), nil
}

func (b *limitedBuf) cap(max int64) string {
	if int64(len(b.data)) > max {
		return string(b.data[:max]) + "\n[output truncated]"
	}
	return string(b.data)
}
