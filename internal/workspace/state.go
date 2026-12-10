// Package workspace implements the workspace state machine, descriptor, and
// persisted store.
package workspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// State enumerates workspace lifecycle states.
type State string

const (
	StateProvisioning State = "PROVISIONING"
	StateInitializing State = "INITIALIZING"
	StateDeploying    State = "DEPLOYING"
	StateConnecting   State = "CONNECTING"
	StateReady        State = "READY"
	StateDegraded     State = "DEGRADED"
	StateStopping     State = "STOPPING"
	StateStopped      State = "STOPPED"
	StateFailed       State = "FAILED"
	StateExpired      State = "EXPIRED"
)

var transitions = map[State][]State{
	StateProvisioning: {StateInitializing, StateFailed},
	StateInitializing: {StateDeploying, StateFailed},
	StateDeploying:    {StateConnecting, StateFailed},
	StateConnecting:   {StateReady, StateFailed},
	StateReady:        {StateDegraded, StateStopping, StateExpired, StateFailed},
	StateDegraded:     {StateReady, StateStopping, StateExpired, StateFailed},
	StateStopping:     {StateStopped},
	StateStopped:      {}, // terminal
	StateFailed:       {}, // terminal
	StateExpired:      {}, // terminal
}

// CanTransition reports whether from -> to is allowed.
func CanTransition(from, to State) bool {
	for _, t := range transitions[from] {
		if t == to {
			return true
		}
	}
	return false
}

// AllowedTransitions lists the states reachable from s.
func AllowedTransitions(s State) []State {
	return append([]State(nil), transitions[s]...)
}

// Descriptor is the persisted workspace record (the "workspace descriptor"
// published at deployment time). Secret material is never stored here.
type Descriptor struct {
	WorkspaceID  string    `json:"workspace_id"`
	RunnerID     string    `json:"runner_id,omitempty"`
	RunnerType   string    `json:"runner_type,omitempty"`
	OS           string    `json:"os,omitempty"`
	Arch         string    `json:"arch,omitempty"`
	PrivateIPs   []string  `json:"private_ips,omitempty"`
	PublicIP     string    `json:"public_ip,omitempty"`
	PublicIP6    string    `json:"public_ipv6,omitempty"`
	MCPEndpoint  string    `json:"mcp_endpoint,omitempty"`
	MCPLocalAddr string    `json:"mcp_local_addr,omitempty"`
	SSHEndpoint  string    `json:"ssh_endpoint,omitempty"`
	AuthHint     string    `json:"auth_hint,omitempty"` // e.g. "bearer token in <state-dir>/auth-token"
	CreatedAt    time.Time `json:"created_at"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
	LastActive   time.Time `json:"last_active,omitempty"`
	State        State     `json:"state"`
	HealthStatus string    `json:"health_status,omitempty"`
	Tunnel       string    `json:"tunnel_backend,omitempty"`
}

// Store persists a Descriptor to <state-dir>/workspace.json with atomic
// writes. It is safe for concurrent use.
type Store struct {
	mu   sync.Mutex
	path string
}

// NewStore builds a Store rooted at dir.
func NewStore(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("workspace: empty state dir")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("workspace: create state dir: %w", err)
	}
	return &Store{path: filepath.Join(dir, "workspace.json")}, nil
}

// Save atomically writes the descriptor.
func (s *Store) Save(d Descriptor) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return fmt.Errorf("workspace: marshal descriptor: %w", err)
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("workspace: write temp state: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("workspace: atomic rename: %w", err)
	}
	return nil
}

// Load reads the descriptor.
func (s *Store) Load() (Descriptor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := os.ReadFile(s.path)
	if err != nil {
		return Descriptor{}, fmt.Errorf("workspace: read state: %w", err)
	}
	var d Descriptor
	if err := json.Unmarshal(data, &d); err != nil {
		return Descriptor{}, fmt.Errorf("workspace: parse state: %w", err)
	}
	return d, nil
}

// Path returns the state file path.
func (s *Store) Path() string { return s.path }
