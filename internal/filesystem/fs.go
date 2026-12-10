// Package filesystem implements the guarded workspace file operations exposed
// through MCP tools.
package filesystem

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github-runner-mcp/internal/security"
)

// ErrTooLarge reports a size-limit violation.
var ErrTooLarge = errors.New("file exceeds the configured size limit")

// ErrBinary reports a binary payload where text was expected.
var ErrBinary = errors.New("file appears to be binary; binary content is not returned by read_file")

// FileInfo is the portable metadata returned by the file tools.
type FileInfo struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	Mode    string    `json:"mode"`
	IsDir   bool      `json:"is_dir"`
	ModTime time.Time `json:"mod_time"`
}

// Service performs filesystem operations confined to the workspace root.
type Service struct {
	guard       *security.FSGuard
	maxFileSize int64
}

// New builds a filesystem Service.
func New(guard *security.FSGuard, maxFileSize int64) *Service {
	return &Service{guard: guard, maxFileSize: maxFileSize}
}

// List returns the entries of a directory (non-recursive). The directory
// itself must exist inside the workspace.
func (s *Service) List(path string) ([]FileInfo, error) {
	resolved, err := s.guard.ResolveExisting(path)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(resolved)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", path, err)
	}
	out := make([]FileInfo, 0, len(entries))
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue // raced or permission issue; skip entry
		}
		out = append(out, FileInfo{
			Name:    e.Name(),
			Path:    s.rel(e.Name(), path),
			Size:    info.Size(),
			Mode:    info.Mode().String(),
			IsDir:   e.IsDir(),
			ModTime: info.ModTime(),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir // directories first
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// Read returns the text content of a file, enforcing the size limit and
// refusing binary payloads.
func (s *Service) Read(path string) (string, error) {
	resolved, err := s.guard.ResolveExisting(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", path, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory", path)
	}
	if info.Size() > s.maxFileSize {
		return "", fmt.Errorf("%w: %s is %d bytes, limit is %d", ErrTooLarge, path, info.Size(), s.maxFileSize)
	}
	f, err := os.Open(resolved)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	// Sniff the first bytes for a NUL byte (cheap binary heuristic).
	sniff := make([]byte, 8192)
	n, _ := io.ReadFull(f, sniff)
	if n > 0 && strings.ContainsRune(string(sniff[:n]), 0) {
		return "", fmt.Errorf("%w: %s", ErrBinary, path)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	data, err := io.ReadAll(io.LimitReader(f, s.maxFileSize+1))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	if int64(len(data)) > s.maxFileSize {
		return "", fmt.Errorf("%w: %s is larger than %d bytes", ErrTooLarge, path, s.maxFileSize)
	}
	return string(data), nil
}

// Write atomically writes content to a path inside the workspace. Existing
// files are only replaced when overwrite is true. The file is created with
// owner-only permissions.
func (s *Service) Write(path, content string, overwrite bool) (FileInfo, error) {
	if int64(len(content)) > s.maxFileSize {
		return FileInfo{}, fmt.Errorf("%w: payload is %d bytes, limit is %d", ErrTooLarge, len(content), s.maxFileSize)
	}
	resolved, err := s.guard.ResolveNew(path)
	if err != nil {
		return FileInfo{}, err
	}
	if resolved == s.guard.Root() {
		return FileInfo{}, errors.New("refusing to write the workspace root itself")
	}
	if !overwrite {
		if _, statErr := os.Lstat(resolved); statErr == nil {
			return FileInfo{}, fmt.Errorf("%s already exists (set overwrite to replace it)", path)
		}
	}
	// Ensure parent directories exist (inside the guard's root).
	if err := os.MkdirAll(filepath.Dir(resolved), 0o755); err != nil {
		return FileInfo{}, fmt.Errorf("create parent dirs: %w", err)
	}
	tmp := resolved + ".tmp-ws"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return FileInfo{}, fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(tmp, resolved); err != nil {
		_ = os.Remove(tmp)
		return FileInfo{}, fmt.Errorf("rename into place: %w", err)
	}
	return s.info(resolved)
}

// Delete removes a file or an empty directory inside the workspace. The root
// itself cannot be deleted.
func (s *Service) Delete(path string) error {
	resolved, err := s.guard.ResolveExisting(path)
	if err != nil {
		return err
	}
	if resolved == s.guard.Root() {
		return errors.New("refusing to delete the workspace root")
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return err
	}
	if info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
		return os.Remove(resolved) // empty directories only
	}
	return os.Remove(resolved)
}

// Mkdir creates a directory (with parents when recursive) inside the workspace.
func (s *Service) Mkdir(path string, recursive bool) (string, error) {
	resolved, err := s.guard.ResolveNew(path)
	if err != nil {
		return "", err
	}
	if resolved == s.guard.Root() {
		return s.guard.Root(), nil
	}
	if recursive {
		if err := os.MkdirAll(resolved, 0o755); err != nil {
			return "", fmt.Errorf("mkdir -p %s: %w", path, err)
		}
	} else {
		if err := os.Mkdir(resolved, 0o755); err != nil {
			return "", fmt.Errorf("mkdir %s: %w", path, err)
		}
	}
	return resolved, nil
}

// Search walks the workspace (starting at path) and returns files whose names
// match the glob pattern. Symlinked directories are not followed.
func (s *Service) Search(path, pattern string, maxResults int) ([]string, error) {
	if pattern == "" {
		return nil, errors.New("search pattern must not be empty")
	}
	resolved, err := s.guard.ResolveExisting(path)
	if err != nil {
		return nil, err
	}
	if maxResults <= 0 {
		maxResults = 200
	}
	var matches []string
	err = filepath.WalkDir(resolved, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable subtree: skip silently
		}
		if d.IsDir() {
			if p != resolved && d.Type()&fs.ModeSymlink != 0 {
				return fs.SkipDir // do not follow symlinked directories
			}
			return nil
		}
		ok, matchErr := filepath.Match(pattern, d.Name())
		if matchErr != nil {
			return matchErr
		}
		if ok {
			if rel, relErr := filepath.Rel(s.guard.Root(), p); relErr == nil {
				matches = append(matches, rel)
			}
			if len(matches) >= maxResults {
				return fs.SkipAll
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.SkipAll) {
		return nil, err
	}
	return matches, nil
}

// Stat returns metadata for a file or directory.
func (s *Service) Stat(path string) (FileInfo, error) {
	resolved, err := s.guard.ResolveExisting(path)
	if err != nil {
		return FileInfo{}, err
	}
	return s.info(resolved)
}

// info builds FileInfo from an already-resolved absolute path.
func (s *Service) info(resolved string) (FileInfo, error) {
	info, err := os.Stat(resolved)
	if err != nil {
		return FileInfo{}, err
	}
	rel, err := filepath.Rel(s.guard.Root(), resolved)
	if err != nil {
		rel = resolved
	}
	return FileInfo{
		Name:    filepath.Base(resolved),
		Path:    filepath.ToSlash(rel),
		Size:    info.Size(),
		Mode:    info.Mode().String(),
		IsDir:   info.IsDir(),
		ModTime: info.ModTime(),
	}, nil
}

// rel joins a directory entry name to the user-visible relative path.
func (s *Service) rel(name, parent string) string {
	if parent == "" || parent == "." {
		return filepath.ToSlash(name)
	}
	return filepath.ToSlash(filepath.Join(parent, name))
}
