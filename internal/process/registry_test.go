package process

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestStartEchoAndOutput(t *testing.T) {
	r := NewRegistry(4, 1<<20)
	p, err := r.Start(context.Background(), "echo", []string{"hello", "registry"}, "", nil)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	select {
	case <-p.waitDone():
	case <-time.After(5 * time.Second):
		t.Fatal("echo did not finish")
	}
	out, err := r.Output(p.ID)
	if err != nil {
		t.Fatalf("output: %v", err)
	}
	if !strings.Contains(out.Stdout, "hello registry") {
		t.Fatalf("stdout %q", out.Stdout)
	}
	got, err := r.Get(p.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ExitCode == nil || *got.ExitCode != 0 {
		t.Fatalf("exit code %+v", got.ExitCode)
	}
	if !got.Exited {
		t.Fatal("process should be marked exited")
	}
}

func TestTerminateLongRunning(t *testing.T) {
	r := NewRegistry(4, 1<<20)
	p, err := r.Start(context.Background(), "sleep", []string{"60"}, "", nil)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	status, err := r.Terminate(p.ID, 3*time.Second)
	if err != nil {
		t.Fatalf("terminate: %v", err)
	}
	if status != "terminated" {
		t.Fatalf("status %q", status)
	}
	select {
	case <-p.waitDone():
	case <-time.After(5 * time.Second):
		t.Fatal("terminated process did not exit")
	}
}

func TestRegistryLimit(t *testing.T) {
	r := NewRegistry(1, 1<<20)
	p1, err := r.Start(context.Background(), "sleep", []string{"5"}, "", nil)
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	if _, err := r.Start(context.Background(), "sleep", []string{"5"}, "", nil); err != ErrRegistryFull {
		t.Fatalf("want ErrRegistryFull, got %v", err)
	}
	_, _ = r.Terminate(p1.ID, 2*time.Second)
	// After termination the slot frees up eventually (process exits).
	waitFor(t, func() bool { return len(r.List()) == 1 && r.List()[0].Exited })
	if _, err := r.Start(context.Background(), "true", nil, "", nil); err != nil {
		t.Fatalf("start after terminate: %v", err)
	}
}

func TestOutputCap(t *testing.T) {
	r := NewRegistry(2, 100) // 100 bytes cap
	p, err := r.Start(context.Background(), "sh", []string{"-c", "for i in $(seq 1 50); do printf 'abcdefghij'; done"}, "", nil)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	waitFor(t, func() bool {
		got, _ := r.Get(p.ID)
		return got != nil && got.Exited
	})
	out, err := r.Output(p.ID)
	if err != nil {
		t.Fatalf("output: %v", err)
	}
	if len(out.Stdout) > 200 {
		t.Fatalf("stdout length %d exceeds cap", len(out.Stdout))
	}
	if !out.Truncated {
		t.Fatal("output should be marked truncated")
	}
}

func TestUnknownProcess(t *testing.T) {
	r := NewRegistry(1, 1024)
	if _, err := r.Get(999); err != ErrNotFound {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	if _, err := r.Output(999); err != ErrNotFound {
		t.Fatalf("output: want ErrNotFound, got %v", err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition not met within deadline")
}
