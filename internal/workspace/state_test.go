package workspace

import (
	"testing"
	"time"
)

func TestCanTransition_HappyPath(t *testing.T) {
	chain := []State{StateProvisioning, StateInitializing, StateDeploying, StateConnecting, StateReady}
	for i := 0; i < len(chain)-1; i++ {
		if !CanTransition(chain[i], chain[i+1]) {
			t.Fatalf("%s -> %s should be allowed", chain[i], chain[i+1])
		}
	}
}

func TestCanTransition_RejectsSkips(t *testing.T) {
	illegal := [][2]State{
		{StateProvisioning, StateReady},
		{StateReady, StateStopped}, // must pass through STOPPING
		{StateStopped, StateReady}, // terminal
		{StateExpired, StateReady}, // terminal
		{StateProvisioning, StateStopping},
	}
	for _, c := range illegal {
		if CanTransition(c[0], c[1]) {
			t.Fatalf("%s -> %s should be rejected", c[0], c[1])
		}
	}
}

func TestCanTransition_DegradedRecovery(t *testing.T) {
	if !CanTransition(StateReady, StateDegraded) {
		t.Fatal("READY -> DEGRADED should be allowed")
	}
	if !CanTransition(StateDegraded, StateReady) {
		t.Fatal("DEGRADED -> READY should be allowed")
	}
	if !CanTransition(StateReady, StateStopping) {
		t.Fatal("READY -> STOPPING should be allowed")
	}
	if !CanTransition(StateStopping, StateStopped) {
		t.Fatal("STOPPING -> STOPPED should be allowed")
	}
	if !CanTransition(StateReady, StateExpired) {
		t.Fatal("READY -> EXPIRED should be allowed")
	}
}

func TestStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	created := time.Now().UTC().Truncate(time.Second)
	want := Descriptor{
		WorkspaceID: "ws-test",
		RunnerType:  "github-hosted",
		OS:          "linux",
		Arch:        "amd64",
		PrivateIPs:  []string{"10.0.0.5"},
		PublicIP:    "203.0.113.7",
		MCPEndpoint: "https://random.trycloudflare.com/mcp",
		CreatedAt:   created,
		ExpiresAt:   created.Add(6 * time.Hour),
		State:       StateReady,
	}
	if err := store.Save(want); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, err := store.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got.WorkspaceID != want.WorkspaceID || got.MCPEndpoint != want.MCPEndpoint ||
		got.State != want.State || got.PublicIP != want.PublicIP {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	if len(got.PrivateIPs) != 1 || got.PrivateIPs[0] != "10.0.0.5" {
		t.Fatalf("private ips: %+v", got.PrivateIPs)
	}
}

func TestStoreRejectsEmptyDir(t *testing.T) {
	if _, err := NewStore(""); err == nil {
		t.Fatal("empty state dir must be rejected")
	}
}
