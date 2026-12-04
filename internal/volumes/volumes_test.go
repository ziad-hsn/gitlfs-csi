package volumes

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/git"
	"github.com/ziad-hsn/gitlfs-csi/internal/git/gittest"
)

func TestMain(m *testing.M) { gittest.Main(m) }

// counter counts the clones that have ended.
type counter struct {
	done, failed atomic.Int32
}

func (c *counter) CloneDone(_ time.Duration, err error) {
	c.done.Add(1)
	if err != nil {
		c.failed.Add(1)
	}
}

func openStore(t *testing.T, root string) (*Store, *counter) {
	t.Helper()
	c := &counter{}
	s, err := Open(root, gittest.Runner(t, 0), WithRecorder(c))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, c
}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// source returns the older commit without LFS files of the first test repository: quick to clone.
func source(t *testing.T) Source {
	t.Helper()
	repo := gittest.Repositories(t)[0]
	return Source{URL: repo.URL, Commit: repo.NonTip[0], Credentials: gittest.Credentials(t)}
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func TestEnsureClonesOncePerVolume(t *testing.T) {
	s, clones := openStore(t, t.TempDir())
	src := source(t)
	if err := s.AddReference("volume-a", "/pods/1/target"); err != nil {
		t.Fatal(err)
	}
	if path, ok := s.Tree("volume-a"); ok {
		t.Fatalf("a tree before the clone: %s", path)
	}
	tree, err := s.Ensure(testCtx(t), "volume-a", src)
	if err != nil {
		t.Fatal(err)
	}
	if path, ok := s.Tree("volume-a"); !ok || path != tree {
		t.Fatalf("Tree after the clone: %q, %v; want %q", path, ok, tree)
	}
	if _, err := os.Stat(filepath.Join(tree, "data", "config.json")); err != nil {
		t.Fatalf("the tree lacks a file of the commit: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(tree, ".git")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the tree contains .git: %v", err)
	}
	if info, err := os.Stat(tree); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("tree directory: %v, %v", info, err)
	}
	again, err := s.Ensure(testCtx(t), "volume-a", src)
	if err != nil || again != tree {
		t.Fatalf("second call: %q, %v", again, err)
	}
	if got := clones.done.Load(); got != 1 {
		t.Fatalf("%d clones for one volume, want 1", got)
	}

	// Another volume of the same commit is a clone of its own.
	if err := s.AddReference("volume-b", "/pods/2/target"); err != nil {
		t.Fatal(err)
	}
	other, err := s.Ensure(testCtx(t), "volume-b", src)
	if err != nil || other == tree {
		t.Fatalf("second volume: %q, %v", other, err)
	}
	if got := clones.done.Load(); got != 2 {
		t.Fatalf("%d clones for two volumes, want 2", got)
	}
	if u, err := s.Usage(); err != nil || u.Volumes != 2 {
		t.Fatalf("usage %+v, %v", u, err)
	}
	if left := names(t, filepath.Join(s.root, "tmp")); len(left) != 0 {
		t.Fatalf("left in tmp: %q", left)
	}
}

func TestConcurrentCallsShareOneClone(t *testing.T) {
	s, clones := openStore(t, t.TempDir())
	src := source(t)
	if err := s.AddReference("volume", "/pods/1/target"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	trees := make([]string, 6)
	errs := make([]error, 6)
	for i := range trees {
		wg.Go(func() { trees[i], errs[i] = s.Ensure(testCtx(t), "volume", src) })
	}
	wg.Wait()
	for i := range trees {
		if errs[i] != nil || trees[i] != trees[0] {
			t.Fatalf("call %d: %q, %v", i, trees[i], errs[i])
		}
	}
	if got := clones.done.Load(); got != 1 {
		t.Fatalf("%d clones, want 1", got)
	}
}

// A volume's files stay while any reference is left and go with the last.
func TestReferences(t *testing.T) {
	s, _ := openStore(t, t.TempDir())
	src := source(t)
	for _, target := range []string{"/pods/1/target", "/pods/2/target"} {
		if err := s.AddReference("volume", target); err != nil {
			t.Fatal(err)
		}
	}
	tree, err := s.Ensure(testCtx(t), "volume", src)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveReference("volume", "/pods/1/target"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tree); err != nil {
		t.Fatalf("the tree went with a reference still left: %v", err)
	}
	// Repeating a removal, and removing what was never added, change nothing.
	for _, target := range []string{"/pods/1/target", "/pods/9/target"} {
		if err := s.RemoveReference("volume", target); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(tree); err != nil {
		t.Fatalf("the tree went: %v", err)
	}
	if err := s.RemoveReference("volume", "/pods/2/target"); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"volumes", "refs", "tmp"} {
		if left := names(t, filepath.Join(s.root, dir)); len(left) != 0 {
			t.Fatalf("left in %s after the last reference: %q", dir, left)
		}
	}
	if err := s.RemoveReference("unknown-volume", "/pods/1/target"); err != nil {
		t.Fatal(err)
	}
}

// A caller that stops waiting leaves the clone running; a later call gets its result.
func TestEnsureOutlivesItsCaller(t *testing.T) {
	s, clones := openStore(t, t.TempDir())
	repo := gittest.Repositories(t)[0]
	src := Source{URL: repo.URL, Commit: repo.Tip, Credentials: gittest.Credentials(t)}
	if err := s.AddReference("volume", "/pods/1/target"); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := s.Ensure(short, "volume", src); !errors.Is(err, ErrCloning) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want ErrCloning with the deadline, got %v", err)
	}
	tree, err := s.Ensure(testCtx(t), "volume", src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(tree, "data", "SHA256SUMS")); err != nil {
		t.Fatal(err)
	}
	if got := clones.done.Load(); got != 1 {
		t.Fatalf("%d clones, want the one that was started first", got)
	}
}

// Removing a volume's last reference stops its clone.
func TestRemovingTheLastReferenceStopsTheClone(t *testing.T) {
	s, clones := openStore(t, t.TempDir())
	src := Source{URL: gittest.SilentServer(t), Commit: strings.Repeat("ab", 20)}
	if err := s.AddReference("volume", "/pods/1/target"); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := s.Ensure(testCtx(t), "volume", src)
		result <- err
	}()
	// Give git time to start and connect.
	time.Sleep(500 * time.Millisecond)
	if err := s.RemoveReference("volume", "/pods/1/target"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the clone went on after the last reference was removed")
	}
	if clones.failed.Load() != 1 {
		t.Fatalf("%d failed clones recorded, want 1", clones.failed.Load())
	}
	for _, dir := range []string{"volumes", "refs", "tmp"} {
		if left := names(t, filepath.Join(s.root, dir)); len(left) != 0 {
			t.Fatalf("left in %s: %q", dir, left)
		}
	}
}

// A failed clone is reported once; the call after that starts a new one.
func TestAFailedCloneCanBeTriedAgain(t *testing.T) {
	s, clones := openStore(t, t.TempDir())
	src := source(t)
	bad := src
	bad.Commit = strings.Repeat("ab", 20)
	if err := s.AddReference("volume", "/pods/1/target"); err != nil {
		t.Fatal(err)
	}
	_, err := s.Ensure(testCtx(t), "volume", bad)
	if ge, ok := errors.AsType[*git.Error](err); !ok || ge.Reason() != git.ReasonNoCommit {
		t.Fatalf("want a clone that failed for the missing commit, got %v", err)
	}
	if _, err := s.Ensure(testCtx(t), "volume", src); err != nil {
		t.Fatalf("the next call did not start over: %v", err)
	}
	if done, failed := clones.done.Load(), clones.failed.Load(); done != 2 || failed != 1 {
		t.Fatalf("%d clones of which %d failed, want 2 and 1", done, failed)
	}
}

// Opening a store again keeps the volumes that are referred to, without cloning, and removes
// what a previous run left behind.
func TestOpenAfterARestart(t *testing.T) {
	root := t.TempDir()
	s, _ := openStore(t, root)
	src := source(t)
	for _, v := range []string{"kept", "orphan"} {
		if err := s.AddReference(v, "/pods/"+v+"/target"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Ensure(testCtx(t), v, src); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	// What a driver that died could leave: a volume whose reference is gone, and an unfinished clone.
	if err := os.RemoveAll(filepath.Join(root, "refs", digest("orphan"))); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "tmp", "half-123", "volume", "tree"), 0o755); err != nil {
		t.Fatal(err)
	}

	again, clones := openStore(t, root)
	if got := names(t, filepath.Join(root, "volumes")); len(got) != 1 || got[0] != digest("kept") {
		t.Fatalf("volumes after the restart: %q", got)
	}
	if left := names(t, filepath.Join(root, "tmp")); len(left) != 0 {
		t.Fatalf("left in tmp: %q", left)
	}
	tree, err := again.Ensure(testCtx(t), "kept", src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(tree, "data", "config.json")); err != nil {
		t.Fatal(err)
	}
	if got := clones.done.Load(); got != 0 {
		t.Fatalf("%d clones after the restart, want none", got)
	}
}

func TestOpenAndCheckWritable(t *testing.T) {
	if _, err := Open("relative/path", gittest.Runner(t, 0)); err == nil {
		t.Fatal("a relative path was accepted")
	}
	root := t.TempDir()
	s, _ := openStore(t, root)
	if err := s.CheckWritable(); err != nil {
		t.Fatal(err)
	}
	if left := names(t, filepath.Join(root, "tmp")); len(left) != 0 {
		t.Fatalf("the check left %q", left)
	}
	if os.Geteuid() != 0 {
		if err := os.Chmod(filepath.Join(root, "tmp"), 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(filepath.Join(root, "tmp"), 0o755); err != nil {
				t.Error(err)
			}
		})
		if err := s.CheckWritable(); err == nil {
			t.Fatal("no error for a store that cannot be written to")
		}
	}
}
