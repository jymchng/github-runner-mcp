// Package security also contains the filesystem guard that confines every
// workspace filesystem operation to the workspace root.
package security

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrOutsideWorkspace is returned when a path escapes the workspace root.
var ErrOutsideWorkspace = errors.New("path resolves outside the workspace root")

// FSGuard confines filesystem operations to a workspace root. All resolution
// follows symlinks, so a symlink pointing outside the root is treated exactly
// like a traversal attempt.
type FSGuard struct {
	root string
}

// NewFSGuard creates a guard for the given root. The root must exist and may
// itself be a symlink (it is resolved once at creation time).
func NewFSGuard(root string) (*FSGuard, error) {
	if root == "" {
		return nil, errors.New("fsguard: empty workspace root")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("fsguard: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if os.IsNotExist(err) {
			// Create the root on first use; parent chain must exist.
			if mkErr := os.MkdirAll(abs, 0o755); mkErr != nil {
				return nil, fmt.Errorf("fsguard: create root: %w", mkErr)
			}
			resolved = abs
		} else {
			return nil, fmt.Errorf("fsguard: resolve root: %w", err)
		}
	}
	// Re-resolve after possible creation.
	if resolved, err = filepath.EvalSymlinks(resolved); err != nil {
		return nil, fmt.Errorf("fsguard: resolve root: %w", err)
	}
	if !filepath.IsAbs(resolved) {
		return nil, fmt.Errorf("fsguard: root %q is not absolute", resolved)
	}
	return &FSGuard{root: resolved}, nil
}

// Root returns the resolved workspace root.
func (g *FSGuard) Root() string { return g.root }

// contains reports whether p is g.root or a path inside it.
func (g *FSGuard) contains(p string) bool {
	return isInside(p, g.root)
}

func isInside(p, root string) bool {
	if p == root {
		return true
	}
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ResolveExisting resolves p against the workspace root, following symlinks on
// every component including the final one. The target must exist.
func (g *FSGuard) ResolveExisting(p string) (string, error) {
	clean := g.cleanJoin(p)
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", err // os.IsNotExist etc. surfaced to callers
	}
	if !g.contains(resolved) {
		return "", fmt.Errorf("%w: %s", ErrOutsideWorkspace, p)
	}
	return resolved, nil
}

// ResolveNew resolves p for a file or directory that may not exist yet. The
// deepest existing ancestor is resolved through symlinks and the remainder of
// the path is re-joined verbatim, so no non-final component may be a symlink
// that escapes (it would be resolved and detected).
func (g *FSGuard) ResolveNew(p string) (string, error) {
	clean := g.cleanJoin(p)
	dir := clean
	for {
		if _, err := os.Lstat(dir); err == nil {
			// Exists (possibly as a symlink): resolve fully and re-check.
			resolved, rerr := filepath.EvalSymlinks(dir)
			if rerr != nil {
				return "", rerr
			}
			if !g.contains(resolved) {
				return "", fmt.Errorf("%w: %s", ErrOutsideWorkspace, p)
			}
			if dir == clean {
				return resolved, nil
			}
			// Join the non-existing remainder onto the resolved ancestor.
			rel, rerr := filepath.Rel(dir, clean)
			if rerr != nil {
				return "", rerr
			}
			return filepath.Join(resolved, rel), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("%w: %s", ErrOutsideWorkspace, p)
		}
		dir = parent
	}
}

// cleanJoin validates p lexically before touching the filesystem: absolute
// paths are only allowed when they already point inside the root.
func (g *FSGuard) cleanJoin(p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(g.root, p))
}
