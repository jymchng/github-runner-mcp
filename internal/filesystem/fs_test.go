package filesystem

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github-runner-mcp/internal/security"
)

func newService(t *testing.T, maxSize int64) (*Service, string) {
	t.Helper()
	g, err := security.NewFSGuard(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return New(g, maxSize), g.Root()
}

func TestWriteReadDelete(t *testing.T) {
	svc, _ := newService(t, 1<<20)

	if _, err := svc.Write("dir/hello.txt", "hello world", false); err != nil {
		t.Fatalf("write: %v", err)
	}
	content, err := svc.Read("dir/hello.txt")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if content != "hello world" {
		t.Fatalf("read got %q", content)
	}

	// overwrite=false must reject a second write
	if _, err := svc.Write("dir/hello.txt", "again", false); err == nil {
		t.Fatal("second write without overwrite should fail")
	}
	if _, err := svc.Write("dir/hello.txt", "again", true); err != nil {
		t.Fatalf("overwrite write: %v", err)
	}

	if err := svc.Delete("dir/hello.txt"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := svc.Read("dir/hello.txt"); err == nil {
		t.Fatal("read after delete should fail")
	}
}

func TestReadBinaryRejected(t *testing.T) {
	svc, _ := newService(t, 1<<20)
	bin := []byte{0x00, 0x01, 0x02, 0x00, 0x03}
	if err := os.WriteFile(filepath.Join(svc.guard.Root(), "bin.dat"), bin, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Read("bin.dat"); !errors.Is(err, ErrBinary) {
		t.Fatalf("want ErrBinary, got %v", err)
	}
}

func TestSizeLimit(t *testing.T) {
	svc, _ := newService(t, 16)
	if _, err := svc.Write("big.txt", "0123456789abcdefghij", false); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
	// Oversized file on disk is rejected on read.
	if err := os.WriteFile(filepath.Join(svc.guard.Root(), "big2.txt"), make([]byte, 64), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Read("big2.txt"); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("read: want ErrTooLarge, got %v", err)
	}
}

func TestListAndSearch(t *testing.T) {
	svc, _ := newService(t, 1<<20)
	for _, name := range []string{"a.go", "b_test.go", "c.txt"} {
		if _, err := svc.Write(name, "x", false); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(svc.guard.Root(), "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Write("sub/d.go", "x", false); err != nil {
		t.Fatal(err)
	}

	files, err := svc.List(".")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(files) != 4 { // 3 files + sub directory
		t.Fatalf("list returned %d entries, want 4", len(files))
	}

	matches, err := svc.Search(".", "*.go", 0)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(matches) != 3 { // a.go, b_test.go, sub/d.go
		t.Fatalf("search returned %v, want 3 matches", matches)
	}
}

func TestDeleteRootRefused(t *testing.T) {
	svc, _ := newService(t, 1<<20)
	if err := svc.Delete("."); err == nil {
		t.Fatal("deleting workspace root must be refused")
	}
	if err := svc.Delete(""); err == nil {
		t.Fatal("deleting workspace root must be refused")
	}
}

func TestMkdir(t *testing.T) {
	svc, _ := newService(t, 1<<20)
	if _, err := svc.Mkdir("a/b/c", true); err != nil {
		t.Fatalf("mkdir recursive: %v", err)
	}
	info, err := svc.Stat("a/b/c")
	if err != nil || !info.IsDir {
		t.Fatalf("stat after mkdir: %v %+v", err, info)
	}
	// Non-recursive on missing parent fails.
	if _, err := svc.Mkdir("x/y/z", false); err == nil {
		t.Fatal("non-recursive mkdir with missing parent should fail")
	}
}

func TestSymlinkEscapeRejected(t *testing.T) {
	svc, root := newService(t, 1<<20)
	outside := t.TempDir()
	target := filepath.Join(outside, "leak.txt")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "leak")); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Read("leak"); err == nil {
		t.Fatal("reading symlink outside root must fail")
	}
}
