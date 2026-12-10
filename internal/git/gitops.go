// Package git wraps the git CLI for the workspace git tools. All operations
// run inside guard-resolved directories.
package git

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github-runner-mcp/internal/security"
	"github-runner-mcp/internal/terminal"
)

// Service runs git commands inside the workspace.
type Service struct {
	term  *terminal.Service
	guard *security.FSGuard
}

// New builds a git Service.
func New(term *terminal.Service, guard *security.FSGuard) *Service {
	return &Service{term: term, guard: guard}
}

// run executes git with the given args inside dir ("" = root).
func (s *Service) run(ctx context.Context, dir string, args ...string) (string, error) {
	full := append([]string{"-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false"}, args...)
	res, err := s.term.Execute(ctx, "git", full, dir, nil, 60*time.Second)
	if err != nil {
		return "", err
	}
	out := res.Stdout
	if res.Stderr != "" {
		out += res.Stderr
	}
	if res.ExitCode != 0 {
		return out, fmt.Errorf("git %v failed with exit code %d: %s", args, res.ExitCode, strings.TrimSpace(out))
	}
	return out, nil
}

// Status returns porcelain status output including branch info.
func (s *Service) Status(ctx context.Context, dir string) (string, error) {
	return s.run(ctx, dir, "status", "--porcelain=v1", "-b")
}

// Diff returns the working-tree diff (optionally stat-only).
func (s *Service) Diff(ctx context.Context, dir string, statOnly bool) (string, error) {
	args := []string{"diff"}
	if statOnly {
		args = append(args, "--stat")
	}
	out, err := s.run(ctx, dir, args...)
	if err == nil {
		return out, nil
	}
	// git diff exits 1 when there are differences with --exit-code, but we
	// did not request it; surface the error as-is otherwise.
	return out, err
}

// Log returns the last n commits in oneline format.
func (s *Service) Log(ctx context.Context, dir string, n int) (string, error) {
	if n <= 0 {
		n = 20
	}
	if n > 200 {
		n = 200
	}
	return s.run(ctx, dir, "log", "--oneline", "-n", fmt.Sprintf("%d", n))
}

// Branch lists branches and marks the current one.
func (s *Service) Branch(ctx context.Context, dir string) (string, error) {
	return s.run(ctx, dir, "branch", "--list", "-v")
}

// Commit stages (when stageAll) and commits with the given message.
func (s *Service) Commit(ctx context.Context, dir, message string, stageAll bool) (string, error) {
	if stageAll {
		if _, err := s.run(ctx, dir, "add", "-A"); err != nil {
			return "", fmt.Errorf("stage changes: %w", err)
		}
	}
	return s.run(ctx, dir, "commit", "-m", message)
}
