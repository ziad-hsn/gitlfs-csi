package mount

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/ziad-hsn/gitlfs-csi/internal/mount/mounttest"
)

func TestMain(m *testing.M) {
	mounttest.Enter()
	os.Exit(m.Run())
}

// dirs returns a source directory that holds one file and one program, and an empty target.
func dirs(t *testing.T) (source, target string) {
	t.Helper()
	mounttest.Require(t)
	root := t.TempDir()
	source, target = filepath.Join(root, "source"), filepath.Join(root, "target")
	for _, dir := range []string{source, target} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(source, "file"), []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "program"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A test that fails before it unmounts must not leave the mount for the directory's removal.
	t.Cleanup(func() {
		for mounttest.Count(t, target) > 0 {
			if err := unix.Unmount(target, 0); err != nil {
				t.Errorf("unmounting %s: %v", target, err)
				return
			}
		}
	})
	return source, target
}

func flags(t *testing.T, path string) uint64 {
	t.Helper()
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		t.Fatal(err)
	}
	return uint64(st.Flags)
}

func TestBindReadOnly(t *testing.T) {
	source, target := dirs(t)
	if err := BindReadOnly(source, target); err != nil {
		t.Fatal(err)
	}
	if got := mounttest.Count(t, target); got != 1 {
		t.Fatalf("%d mounts at the target, want 1", got)
	}
	content, err := os.ReadFile(filepath.Join(target, "file"))
	if err != nil || string(content) != "content" {
		t.Fatalf("reading through the mount: %q, %v", content, err)
	}
	const want = unix.ST_RDONLY | unix.ST_NOSUID | unix.ST_NODEV
	if got := flags(t, target); got&want != want {
		t.Fatalf("mount flags %#x lack read-only, nosuid or nodev", got)
	}
	if got, original := flags(t, target)&unix.ST_NOEXEC, flags(t, source)&unix.ST_NOEXEC; got != original {
		t.Fatalf("noexec is %#x on the mount and %#x on the source", got, original)
	}

	// Nothing can be changed through the mount; the source stays writable.
	for name, change := range map[string]func() error{
		"create":    func() error { return os.WriteFile(filepath.Join(target, "new"), nil, 0o644) },
		"overwrite": func() error { return os.WriteFile(filepath.Join(target, "file"), []byte("x"), 0o644) },
		"remove":    func() error { return os.Remove(filepath.Join(target, "file")) },
		"chmod":     func() error { return os.Chmod(filepath.Join(target, "file"), 0o600) },
	} {
		if err := change(); !errors.Is(err, unix.EROFS) {
			t.Errorf("%s through the mount: %v, want a read-only file system error", name, err)
		}
	}
	if err := os.WriteFile(filepath.Join(source, "later"), []byte("later"), 0o644); err != nil {
		t.Fatalf("writing to the source: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "later")); err != nil {
		t.Fatalf("a file added to the source is not visible through the mount: %v", err)
	}

	// A repeated call mounts nothing new.
	if err := BindReadOnly(source, target); err != nil {
		t.Fatal(err)
	}
	if got := mounttest.Count(t, target); got != 1 {
		t.Fatalf("%d mounts at the target after a repeated call, want 1", got)
	}
}

// A bind mount that was made but not yet restricted, as after a crash between the two steps, is
// restricted by the next call.
func TestBindReadOnlyFinishesAWritableBind(t *testing.T) {
	source, target := dirs(t)
	if err := unix.Mount(source, target, "", unix.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	if flags(t, target)&unix.ST_RDONLY != 0 {
		t.Fatal("the plain bind mount is read-only already; the test proves nothing")
	}
	if err := BindReadOnly(source, target); err != nil {
		t.Fatal(err)
	}
	if got := mounttest.Count(t, target); got != 1 {
		t.Fatalf("%d mounts at the target, want 1", got)
	}
	if flags(t, target)&unix.ST_RDONLY == 0 {
		t.Fatal("the mount is still writable")
	}
}

func TestBindReadOnlyRejects(t *testing.T) {
	source, target := dirs(t)
	file := filepath.Join(source, "file")
	link := filepath.Join(filepath.Dir(target), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct{ source, target string }{
		"source missing":       {filepath.Join(source, "missing"), target},
		"target missing":       {source, filepath.Join(target, "missing")},
		"source is a file":     {file, target},
		"target is a file":     {source, file},
		"target is a symlink":  {source, link},
		"target under a file":  {source, filepath.Join(file, "below")},
		"source name too long": {filepath.Join(source, strings.Repeat("a", 300)), target},
		"target empty":         {source, ""},
	} {
		if err := BindReadOnly(tt.source, tt.target); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if got := mounttest.Count(t, target); got != 0 {
		t.Fatalf("%d mounts at the target after rejected calls, want 0", got)
	}
}

func TestUnmount(t *testing.T) {
	source, target := dirs(t)
	if err := BindReadOnly(source, target); err != nil {
		t.Fatal(err)
	}

	// A mount that is in use stays.
	held, err := os.Open(filepath.Join(target, "file"))
	if err != nil {
		t.Fatal(err)
	}
	if err := Unmount(target); !errors.Is(err, unix.EBUSY) {
		held.Close()
		t.Fatalf("unmounting a mount with an open file: %v, want EBUSY", err)
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}

	if err := Unmount(target); err != nil {
		t.Fatal(err)
	}
	if got := mounttest.Count(t, target); got != 0 {
		t.Fatalf("%d mounts at the target after unmounting, want 0", got)
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Fatalf("the target is not the empty directory again: %v, %v", entries, err)
	}
	if _, err := os.Stat(filepath.Join(source, "file")); err != nil {
		t.Fatalf("unmounting touched the source: %v", err)
	}

	// Nothing left to do is not an error.
	if err := Unmount(target); err != nil {
		t.Fatalf("unmounting a directory that is not a mount point: %v", err)
	}
	if err := Unmount(filepath.Join(target, "missing")); err != nil {
		t.Fatalf("unmounting a path that does not exist: %v", err)
	}
}
