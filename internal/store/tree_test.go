package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/gitproto"
	"github.com/ziad-hsn/gitlfs-csi/internal/gitproto/gittest"
)

// pointer returns the LFS pointer file for content and the content's object id.
func pointer(content []byte) (file []byte, oid string) {
	sum := sha256.Sum256(content)
	oid = hex.EncodeToString(sum[:])
	return fmt.Appendf(nil, "version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, len(content)), oid
}

// putObject stores content as an LFS object, the way a finished download does.
func putObject(t *testing.T, s *Store, content []byte) string {
	t.Helper()
	_, oid := pointer(content)
	objects := s.Objects()
	if err := os.WriteFile(objects.PartialPath(oid), content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := objects.Complete(oid); err != nil {
		t.Fatal(err)
	}
	return oid
}

// snapshot builds a commit with files and reads it back the way a fetch does.
func snapshot(t *testing.T, files []gittest.File) *gitproto.Snapshot {
	t.Helper()
	commit, pack := gittest.Pack(t, files, 0)
	snap, err := gitproto.ReadSnapshot(bytes.NewReader(pack), commit, gitproto.SnapshotLimits{})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func treeOf(snap *gitproto.Snapshot) Tree {
	return Tree{Repository: RepositoryID("https://git.example.test/team/models.git"), Commit: snap.Commit}
}

// listing describes every entry under dir as "path mode detail", sorted.
func listing(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			out = append(out, fmt.Sprintf("%s/ %o", rel, info.Mode().Perm()))
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			out = append(out, fmt.Sprintf("%s -> %s", rel, target))
		default:
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out = append(out, fmt.Sprintf("%s %o %q", rel, info.Mode().Perm(), data))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// links returns the number of hard links of a file.
func links(t *testing.T, path string) int {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return int(info.Sys().(*syscall.Stat_t).Nlink)
}

func TestBuildTree(t *testing.T) {
	s := openStore(t)
	weights, tool := []byte("weights of the model"), []byte("#!/bin/sh\necho large tool\n")
	weightsOID, toolOID := putObject(t, s, weights), putObject(t, s, tool)
	weightsPointer, _ := pointer(weights)
	toolPointer, _ := pointer(tool)
	snap := snapshot(t, []gittest.File{
		{Path: "models/a/weights.bin", Data: weightsPointer},
		{Path: "models/a/copy-of-weights.bin", Data: weightsPointer},
		{Path: "models/a/config.json", Data: []byte("{}\n")},
		{Path: "bin/run", Data: []byte("#!/bin/sh\n"), Mode: gittest.Executable},
		{Path: "bin/tool", Data: toolPointer, Mode: gittest.Executable},
		{Path: "latest", Data: []byte("models/a"), Mode: gittest.Symlink},
	})
	tree := treeOf(snap)
	if err := buildTree(s, tree, snap); err != nil {
		t.Fatal(err)
	}
	dir, err := s.TreePath(tree)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`bin/ 755`,
		`bin/run 555 "#!/bin/sh\n"`,
		`bin/tool 555 "#!/bin/sh\necho large tool\n"`,
		`latest -> models/a`,
		`models/ 755`,
		`models/a/ 755`,
		`models/a/config.json 444 "{}\n"`,
		`models/a/copy-of-weights.bin 444 "weights of the model"`,
		`models/a/weights.bin 444 "weights of the model"`,
	}
	if got := listing(t, dir); !slices.Equal(got, want) {
		t.Fatalf("tree:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("tree directory: %v, %v", info, err)
	}

	// LFS files are the stored objects themselves; an executable one is a copy.
	object := filepath.Join(s.root, "objects", "sha256", weightsOID[:2], weightsOID)
	a, _ := os.Stat(object)
	b, _ := os.Stat(filepath.Join(dir, "models/a/weights.bin"))
	if !os.SameFile(a, b) || links(t, object) != 3 {
		t.Fatalf("weights.bin is not a hard link to its object (%d links)", links(t, object))
	}
	if got := links(t, filepath.Join(s.root, "objects", "sha256", toolOID[:2], toolOID)); got != 1 {
		t.Fatalf("the executable's object has %d links, want 1", got)
	}
	if left, _ := os.ReadDir(filepath.Join(s.root, "tmp", "trees")); len(left) != 0 {
		t.Fatalf("%d entries left in tmp/trees", len(left))
	}

	// A tree that exists is not built again.
	if err := buildTree(s, tree, snap); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("second build: %v", err)
	}
	if got := listing(t, dir); !slices.Equal(got, want) || links(t, object) != 3 {
		t.Fatal("the second build changed the tree")
	}
}

// The build keeps nothing of the snapshot, so a fetch can drop it before the LFS download.
func TestStartTreeKeepsNothingOfTheSnapshot(t *testing.T) {
	s := openStore(t)
	weights := []byte("weights of the model")
	putObject(t, s, weights)
	weightsPointer, _ := pointer(weights)
	snap := snapshot(t, []gittest.File{
		{Path: "models/weights.bin", Data: weightsPointer},
		{Path: "models/config.json", Data: []byte("{}\n")},
	})
	tree := treeOf(snap)
	freed := make(chan struct{})
	// The entries hold the files' contents; nothing else in the snapshot does.
	runtime.AddCleanup(&snap.Entries[0], func(done chan struct{}) { close(done) }, freed)

	build, err := s.startTree(tree, snap)
	if err != nil {
		t.Fatal(err)
	}
	snap = nil
	deadline := time.After(20 * time.Second)
	for waiting := true; waiting; {
		runtime.GC()
		select {
		case <-freed:
			waiting = false
		case <-deadline:
			t.Fatal("the snapshot is still reachable while the build waits for its objects")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := build.finish(); err != nil {
		t.Fatal(err)
	}
	dir, err := s.TreePath(tree)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`models/ 755`, `models/config.json 444 "{}\n"`, `models/weights.bin 444 "weights of the model"`}
	if got := listing(t, dir); !slices.Equal(got, want) {
		t.Fatalf("tree:\n%s", strings.Join(got, "\n"))
	}
}

// buildTree builds a tree in one go: both steps of a fetch without the download between them.
func buildTree(s *Store, tree Tree, snap *gitproto.Snapshot) error {
	build, err := s.startTree(tree, snap)
	if err != nil {
		return err
	}
	return build.finish()
}

func TestBuildTreeFailsAsAWhole(t *testing.T) {
	present, missing := []byte("this object is in the store"), []byte("this one is not")
	presentPointer, _ := pointer(present)
	missingPointer, missingOID := pointer(missing)
	files := []gittest.File{
		{Path: "a/present.bin", Data: presentPointer},
		{Path: "z/missing.bin", Data: missingPointer},
		{Path: "plain.txt", Data: []byte("text\n")},
	}
	check := func(t *testing.T, s *Store, snap *gitproto.Snapshot, wantInError ...string) {
		t.Helper()
		err := buildTree(s, treeOf(snap), snap)
		if err == nil {
			t.Fatal("the tree was built")
		}
		for _, want := range wantInError {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not contain %q", err, want)
			}
		}
		dir, _ := s.TreePath(treeOf(snap))
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Errorf("a tree directory exists after the failure: %v", err)
		}
		if left, _ := os.ReadDir(filepath.Join(s.root, "tmp", "trees")); len(left) != 0 {
			t.Errorf("%d entries left in tmp/trees", len(left))
		}
	}

	t.Run("an object is missing", func(t *testing.T) {
		s := openStore(t)
		putObject(t, s, present)
		check(t, s, snapshot(t, files), "z/missing.bin", missingOID, "not in the store")
	})
	t.Run("an object has another size than its pointer", func(t *testing.T) {
		s := openStore(t)
		putObject(t, s, present)
		// Stored under the missing object's id, one byte short.
		objects := s.Objects()
		if err := os.WriteFile(objects.PartialPath(missingOID), missing[1:], 0o600); err != nil {
			t.Fatal(err)
		}
		if err := objects.Complete(missingOID); err != nil {
			t.Fatal(err)
		}
		check(t, s, snapshot(t, files), "z/missing.bin", "its pointer says")
	})
	t.Run("the snapshot is of another commit", func(t *testing.T) {
		s := openStore(t)
		snap := snapshot(t, files[2:])
		err := buildTree(s, Tree{Repository: treeOf(snap).Repository, Commit: testCommit}, snap)
		if err == nil || !strings.Contains(err.Error(), "snapshot is of commit") {
			t.Fatalf("got %v", err)
		}
	})
}
