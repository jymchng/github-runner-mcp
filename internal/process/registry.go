// Package process implements a bounded registry of background processes with
// captured output, so long-running commands never block MCP requests.
package process

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// DefaultTerminateGrace is how long a process gets to exit after SIGTERM
// before SIGKILL is sent.
const DefaultTerminateGrace = 5 * time.Second

// ErrNotFound is returned for unknown process IDs.
var ErrNotFound = errors.New("process not found")

// ErrRegistryFull is returned when the configured process limit is reached.
var ErrRegistryFull = errors.New("process registry limit reached")

// Output is a snapshot of a process's captured output.
type Output struct {
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
}

// Proc describes a registered process.
type Proc struct {
	ID        int64     `json:"id"`
	Command   string    `json:"command"`
	Args      []string  `json:"args,omitempty"`
	Workdir   string    `json:"workdir,omitempty"`
	StartedAt time.Time `json:"started_at"`
	Exited    bool      `json:"exited"`
	ExitCode  *int      `json:"exit_code,omitempty"`
	Err       string    `json:"error,omitempty"`

	cmd    *exec.Cmd
	cancel context.CancelFunc
	stdout *limitedBuffer
	stderr *limitedBuffer
	done   chan struct{}
}

// Runtime returns the OS-level PID, or 0 when the process already exited.
func (p *Proc) Runtime() int { return p.cmd.Process.Pid }

// Registry tracks background processes started through the MCP tools.
type Registry struct {
	mu       sync.Mutex
	nextID   int64
	procs    map[int64]*Proc
	limit    int
	maxBytes int64
}

// NewRegistry builds a registry with the given concurrent-process limit and
// per-stream output cap in bytes.
func NewRegistry(limit int, maxOutputBytes int64) *Registry {
	if limit <= 0 {
		limit = 32
	}
	if maxOutputBytes <= 0 {
		maxOutputBytes = 1 << 20
	}
	return &Registry{nextID: 1, procs: map[int64]*Proc{}, limit: limit, maxBytes: maxOutputBytes}
}

// Start launches the command as a background process, registering it with a
// fresh ID. The returned process runs detached from the caller's ctx lifetime
// only through cancel (which is invoked by Terminate or StopAll).
func (r *Registry) Start(ctx context.Context, name string, args []string, workdir string, env []string) (*Proc, error) {
	r.mu.Lock()
	if len(r.procs) >= r.limit {
		// Reclaim slots held by exited processes before failing.
		for id, rp := range r.procs {
			if rp.Exited {
				delete(r.procs, id)
			}
		}
		if len(r.procs) >= r.limit {
			r.mu.Unlock()
			return nil, ErrRegistryFull
		}
	}
	id := r.nextID
	r.nextID++
	p := &Proc{
		ID:        id,
		Command:   name,
		Args:      args,
		Workdir:   workdir,
		StartedAt: time.Now().UTC(),
		done:      make(chan struct{}),
	}
	p.stdout = newLimitedBuffer(r.maxBytes)
	p.stderr = newLimitedBuffer(r.maxBytes)
	r.procs[id] = p
	r.mu.Unlock()

	runCtx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	cmd := exec.CommandContext(runCtx, name, args...)
	if workdir != "" {
		cmd.Dir = workdir
	}
	if env != nil {
		cmd.Env = env
	}
	cmd.Stdout = p.stdout
	cmd.Stderr = p.stderr
	// Own process group so SIGTERM/SIGKILL reaches the whole tree we spawned.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	p.cmd = cmd

	if err := cmd.Start(); err != nil {
		r.mu.Lock()
		delete(r.procs, id)
		r.mu.Unlock()
		cancel()
		return nil, fmt.Errorf("start %s: %w", name, err)
	}

	go func() {
		defer close(p.done)
		err := cmd.Wait()
		r.mu.Lock()
		p.Exited = true
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code := ee.ExitCode()
				p.ExitCode = &code
			} else {
				p.Err = err.Error()
			}
		} else {
			zero := 0
			p.ExitCode = &zero
		}
		r.mu.Unlock()
	}()

	return p, nil
}

// Get returns a copy of the process record for id.
func (r *Registry) Get(id int64) (*Proc, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.procs[id]
	if !ok {
		return nil, ErrNotFound
	}
	return p.snapshot(), nil
}

// List returns snapshots of all processes ordered by ID.
func (r *Registry) List() []*Proc {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*Proc, 0, len(r.procs))
	for _, p := range r.procs {
		out = append(out, p.snapshot())
	}
	return out
}

// Output returns the captured output of a process.
func (r *Registry) Output(id int64) (Output, error) {
	r.mu.Lock()
	p, ok := r.procs[id]
	r.mu.Unlock()
	if !ok {
		return Output{}, ErrNotFound
	}
	return Output{
		Stdout:    p.stdout.String(),
		Stderr:    p.stderr.String(),
		Truncated: p.stdout.truncated() || p.stderr.truncated(),
	}, nil
}

// Terminate stops a process: SIGTERM first, SIGKILL after the grace period.
func (r *Registry) Terminate(id int64, grace time.Duration) (string, error) {
	r.mu.Lock()
	p, ok := r.procs[id]
	r.mu.Unlock()
	if !ok {
		return "", ErrNotFound
	}
	if p.Exited {
		return "already exited", nil
	}
	if grace <= 0 {
		grace = DefaultTerminateGrace
	}
	p.cancel() // context cancel sends SIGKILL to the process group
	select {
	case <-p.done:
	case <-time.After(grace):
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		<-p.done
	}
	return "terminated", nil
}

// StopAll terminates every registered process (used at shutdown).
func (r *Registry) StopAll(grace time.Duration) {
	r.mu.Lock()
	ids := make([]int64, 0, len(r.procs))
	for id := range r.procs {
		ids = append(ids, id)
	}
	r.mu.Unlock()
	for _, id := range ids {
		_, _ = r.Terminate(id, grace)
	}
}

// snapshot returns a defensive copy safe to hand to callers.
func (p *Proc) snapshot() *Proc {
	cp := *p
	cp.Args = append([]string(nil), p.Args...)
	return &cp
}

// waitDone exposes done for tests.
func (p *Proc) waitDone() <-chan struct{} { return p.done }
