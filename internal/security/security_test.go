package security

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func newTestGuard(t *testing.T) *FSGuard {
	t.Helper()
	root := t.TempDir()
	g, err := NewFSGuard(root)
	if err != nil {
		t.Fatalf("NewFSGuard: %v", err)
	}
	return g
}

func TestResolveExisting_InsideRoot(t *testing.T) {
	g := newTestGuard(t)
	if err := os.MkdirAll(filepath.Join(g.Root(), "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g.Root(), "sub", "f.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"sub/f.txt", "sub", ".", "sub/../sub/f.txt"} {
		got, err := g.ResolveExisting(p)
		if err != nil {
			t.Fatalf("ResolveExisting(%q): %v", p, err)
		}
		if !g.contains(got) {
			t.Fatalf("resolved %q outside root", got)
		}
	}
}

func TestResolveExisting_TraversalRejected(t *testing.T) {
	g := newTestGuard(t)
	if err := os.WriteFile(filepath.Join(g.Root(), "ok.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []string{
		"../" + filepath.Base(outside) + "/secret.txt",
		"sub/../../..",
		g.Root() + "/../" + filepath.Base(outside) + "/secret.txt",
	}
	for _, p := range cases {
		if _, err := g.ResolveExisting(p); err == nil {
			t.Fatalf("ResolveExisting(%q) unexpectedly succeeded", p)
		} else if !errors.Is(err, ErrOutsideWorkspace) {
			t.Fatalf("ResolveExisting(%q): want ErrOutsideWorkspace, got %v", p, err)
		}
	}
}

func TestResolveExisting_SymlinkEscapeRejected(t *testing.T) {
	g := newTestGuard(t)
	outside := t.TempDir()
	target := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(target, []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(g.Root(), "evilfile")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	// Resolving the file symlink must be rejected.
	if _, err := g.ResolveExisting("evilfile"); !errors.Is(err, ErrOutsideWorkspace) {
		t.Fatalf("symlink escape: want ErrOutsideWorkspace, got %v", err)
	}
	// A path through a symlinked DIRECTORY must also be rejected.
	outDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outDir, "inner.txt"), []byte("i"), 0o600); err != nil {
		t.Fatal(err)
	}
	dirLink := filepath.Join(g.Root(), "evildir")
	if err := os.Symlink(outDir, dirLink); err != nil {
		t.Fatal(err)
	}
	if _, err := g.ResolveExisting("evildir/inner.txt"); !errors.Is(err, ErrOutsideWorkspace) {
		t.Fatalf("symlinked-dir escape: want ErrOutsideWorkspace, got %v", err)
	}
	// "evilfile/../x" collapses lexically to root/x before symlink evaluation
	// (safe, conservative); it must never succeed in reading outside content.
	if _, err := g.ResolveExisting("evilfile/../secret.txt"); err == nil {
		t.Fatal("traversal through a symlink must never succeed")
	}
}

func TestResolveNew_AllowedInside(t *testing.T) {
	g := newTestGuard(t)
	got, err := g.ResolveNew("a/b/c.txt")
	if err != nil {
		t.Fatalf("ResolveNew: %v", err)
	}
	if !g.contains(got) {
		t.Fatalf("resolved %q outside root", got)
	}
	if filepath.Base(got) != "c.txt" {
		t.Fatalf("unexpected base: %s", got)
	}
}

func TestResolveNew_SymlinkedParentEscapeRejected(t *testing.T) {
	g := newTestGuard(t)
	outside := t.TempDir()
	link := filepath.Join(g.Root(), "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if _, err := g.ResolveNew("escape/newfile.txt"); !errors.Is(err, ErrOutsideWorkspace) {
		t.Fatalf("symlinked parent escape: want ErrOutsideWorkspace, got %v", err)
	}
}

func TestResolveNew_AbsoluteOutsideRejected(t *testing.T) {
	g := newTestGuard(t)
	outside := filepath.Join(t.TempDir(), "nonexistent-file")
	if _, err := g.ResolveNew(outside); !errors.Is(err, ErrOutsideWorkspace) {
		t.Fatalf("absolute outside: want ErrOutsideWorkspace, got %v", err)
	}
}

func TestAuthMiddleware(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef"
	next := &countingHandler{}
	h := AuthMiddleware(token, next)

	// Missing header
	rw := newRecorder()
	r := mustRequest("/mcp")
	h.ServeHTTP(rw, r)
	if rw.code != 401 {
		t.Fatalf("missing header: want 401, got %d", rw.code)
	}

	// Wrong token
	rw = newRecorder()
	r = mustRequest("/mcp")
	r.Header.Set("Authorization", "Bearer wrong-wrong-wrong-wrong-wrong")
	h.ServeHTTP(rw, r)
	if rw.code != 401 {
		t.Fatalf("wrong token: want 401, got %d", rw.code)
	}

	// Correct token
	rw = newRecorder()
	r = mustRequest("/mcp")
	r.Header.Set("Authorization", "Bearer "+token)
	h.ServeHTTP(rw, r)
	if rw.code != 200 {
		t.Fatalf("good token: want 200, got %d", rw.code)
	}
	if next.calls != 1 {
		t.Fatalf("next handler called %d times, want 1", next.calls)
	}
}

type countingHandler struct{ calls int }

func (c *countingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.calls++
	w.WriteHeader(200)
}

type recorder struct {
	code int
}

func newRecorder() *recorder { return &recorder{} }

func (r *recorder) Header() http.Header       { return http.Header{} }
func (r *recorder) Write([]byte) (int, error) { return 0, nil }
func (r *recorder) WriteHeader(c int)         { r.code = c }

func mustRequest(path string) *http.Request {
	r, err := http.NewRequest("POST", "http://localhost"+path, nil)
	if err != nil {
		panic(err)
	}
	return r
}
