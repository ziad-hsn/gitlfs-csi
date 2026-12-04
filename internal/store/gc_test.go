package store

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ziad-hsn/gitlfs-csi/internal/gitproto/gittest"
)

// builtTree stores the given contents as LFS objects, builds a tree whose files point to them,
// and returns the tree.
func builtTree(t *testing.T, s *Store, contents ...string) Tree {
	t.Helper()
	var files []gittest.File
	for _, content := range contents {
		putObject(t, s, []byte(content))
		file, _ := pointer([]byte(content))
		files = append(files, gittest.File{Path: "lfs/" + content, Data: file})
	}
	files = append(files, gittest.File{Path: "plain.txt", Data: []byte(strings.Join(contents, ","))})
	snap := snapshot(t, files)
	tree := treeOf(snap)
	if err := buildTree(s, tree, snap); err != nil {
		t.Fatal(err)
	}
	return tree
}

// contents lists what the store holds: the stored objects by content, the trees by commit, and
// the names in the two tmp directories.
func contents(t *testing.T, s *Store) (objects, trees, tmpObjects, tmpTrees []string) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(s.root, "objects", "sha256", "*", "*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		objects = append(objects, string(data))
	}
	slices.Sort(objects)
	paths, err = filepath.Glob(filepath.Join(s.root, "trees", "*", "*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		trees = append(trees, filepath.Base(path))
	}
	slices.Sort(trees)
	names := func(dir string) []string {
		entries, err := os.ReadDir(filepath.Join(s.root, dir))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range entries {
			out = append(out, e.Name())
		}
		return out
	}
	return objects, trees, names("tmp/objects"), names("tmp/trees")
}

func collect(t *testing.T, s *Store) {
	t.Helper()
	if err := s.Collect(); err != nil {
		t.Fatal(err)
	}
}

func mustAdd(t *testing.T, s *Store, volume string, tree Tree) {
	t.Helper()
	if err := s.AddReference(volume, tree); err != nil {
		t.Fatal(err)
	}
}

func mustRemove(t *testing.T, s *Store, volume string) {
	t.Helper()
	if err := s.RemoveReference(volume); err != nil {
		t.Fatal(err)
	}
}

func TestReferences(t *testing.T) {
	s := openStore(t)
	a := Tree{Repository: repositoryID("https://git.example.test/a.git"), Commit: testCommit}
	b := Tree{Repository: a.Repository, Commit: strings.Repeat("2", 40)}
	if err := s.AddReference("volume", Tree{Repository: "x", Commit: testCommit}); err == nil {
		t.Fatal("a reference to an invalid tree was recorded")
	}
	// Volume ids are opaque; none of them may leave the refs directory.
	for _, volume := range []string{"csi-0123", "", "../../escape", "a/b", strings.Repeat("v", 300)} {
		mustAdd(t, s, volume, a)
	}
	entries, err := os.ReadDir(filepath.Join(s.root, "refs"))
	if err != nil || len(entries) != 5 {
		t.Fatalf("%d reference files, %v", len(entries), err)
	}
	got, err := s.referenced()
	if err != nil || len(got) != 1 {
		t.Fatalf("%v, %v", got, err)
	}
	// A volume has one reference.
	mustAdd(t, s, "csi-0123", b)
	if got, err := s.referenced(); err != nil || len(got) != 2 {
		t.Fatalf("%v, %v", got, err)
	}
	for _, volume := range []string{"csi-0123", "", "../../escape", "a/b", strings.Repeat("v", 300), "never recorded"} {
		mustRemove(t, s, volume)
		mustRemove(t, s, volume)
	}
	if got, err := s.referenced(); err != nil || len(got) != 0 {
		t.Fatalf("%v, %v", got, err)
	}
}

func TestCollect(t *testing.T) {
	s := openStore(t)
	a := builtTree(t, s, "shared", "only in a")
	b := builtTree(t, s, "shared", "only in b")
	mustAdd(t, s, "v1", a)
	mustAdd(t, s, "v2", b)
	mustAdd(t, s, "v3", b)

	collect(t, s)
	if objects, trees, _, _ := contents(t, s); len(objects) != 3 || len(trees) != 2 {
		t.Fatalf("with every tree referenced: objects %q, trees %q", objects, trees)
	}

	mustRemove(t, s, "v1")
	collect(t, s)
	objects, trees, _, _ := contents(t, s)
	if !slices.Equal(objects, []string{"only in b", "shared"}) || !slices.Equal(trees, []string{b.Commit}) {
		t.Fatalf("after the last reference to a: objects %q, trees %q", objects, trees)
	}

	// b has a second reference.
	mustRemove(t, s, "v2")
	collect(t, s)
	if objects, trees, _, _ := contents(t, s); len(objects) != 2 || len(trees) != 1 {
		t.Fatalf("with one reference to b left: objects %q, trees %q", objects, trees)
	}

	mustRemove(t, s, "v3")
	collect(t, s)
	if objects, trees, _, _ := contents(t, s); len(objects) != 0 || len(trees) != 0 {
		t.Fatalf("with no reference left: objects %q, trees %q", objects, trees)
	}
	if left, err := os.ReadDir(filepath.Join(s.root, "trees")); err != nil || len(left) != 0 {
		t.Fatalf("trees/ still has %d entries, %v", len(left), err)
	}
}

// leftovers puts into the store what a fetch leaves when it stops early: a downloaded object no
// tree links to yet, a partial download, and a build directory.
func leftovers(t *testing.T, s *Store) {
	t.Helper()
	putObject(t, s, []byte("downloaded"))
	if err := os.WriteFile(s.Objects().PartialPath(testOID), []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.root, "tmp", "trees", "build", "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestCollectKeepsTheDownloadsOfATreeStillToCome(t *testing.T) {
	s := openStore(t)
	unused := builtTree(t, s, "of the unused tree")
	leftovers(t, s)
	pending := Tree{Repository: unused.Repository, Commit: strings.Repeat("9", 40)}
	mustAdd(t, s, "waiting", pending)

	collect(t, s)
	objects, trees, tmpObjects, tmpTrees := contents(t, s)
	if len(trees) != 0 || len(tmpTrees) != 0 {
		t.Fatalf("trees %q, tmp/trees %q; want both empty", trees, tmpTrees)
	}
	if !slices.Equal(objects, []string{"downloaded", "of the unused tree"}) || len(tmpObjects) != 1 {
		t.Fatalf("objects %q, tmp/objects %q; want both kept while a referenced tree is missing", objects, tmpObjects)
	}

	mustRemove(t, s, "waiting")
	collect(t, s)
	if objects, _, tmpObjects, _ := contents(t, s); len(objects) != 0 || len(tmpObjects) != 0 {
		t.Fatalf("objects %q, tmp/objects %q; want both empty", objects, tmpObjects)
	}
}

func TestCollectLeavesARunningFetchAlone(t *testing.T) {
	s := openStore(t)
	unused := builtTree(t, s, "of the unused tree")
	leftovers(t, s)
	running := &job{done: make(chan struct{})}
	fetching := Tree{Repository: unused.Repository, Commit: strings.Repeat("9", 40)}
	s.jobs[fetching] = running

	collect(t, s)
	objects, trees, tmpObjects, tmpTrees := contents(t, s)
	if len(trees) != 0 {
		t.Fatalf("the unreferenced tree is still there: %q", trees)
	}
	if len(objects) != 2 || len(tmpObjects) != 1 || len(tmpTrees) != 1 {
		t.Fatalf("objects %q, tmp/objects %q, tmp/trees %q; want all kept while a fetch runs", objects, tmpObjects, tmpTrees)
	}

	// A job that has ended, even one whose error nobody has asked for yet, protects nothing.
	close(running.done)
	collect(t, s)
	if objects, _, tmpObjects, tmpTrees := contents(t, s); len(objects) != 0 || len(tmpObjects) != 0 || len(tmpTrees) != 0 {
		t.Fatalf("objects %q, tmp/objects %q, tmp/trees %q; want all empty", objects, tmpObjects, tmpTrees)
	}
}

// Opening a store sorts out what the process before left: half-built trees go, downloads stay
// while a volume waits for their tree.
func TestOpenCollects(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	first, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	kept := builtTree(t, first, "of the kept tree")
	mustAdd(t, first, "mounted", kept)
	leftovers(t, first)
	pending := Tree{Repository: kept.Repository, Commit: strings.Repeat("9", 40)}
	mustAdd(t, first, "waiting", pending)
	first.Close()

	second, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	objects, trees, tmpObjects, tmpTrees := contents(t, second)
	if !slices.Equal(trees, []string{kept.Commit}) || len(tmpTrees) != 0 {
		t.Fatalf("trees %q, tmp/trees %q", trees, tmpTrees)
	}
	if len(objects) != 2 || len(tmpObjects) != 1 {
		t.Fatalf("objects %q, tmp/objects %q; want the downloads kept", objects, tmpObjects)
	}
	mustRemove(t, second, "waiting")
	second.Close()

	third, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer third.Close()
	objects, trees, tmpObjects, _ = contents(t, third)
	if !slices.Equal(objects, []string{"of the kept tree"}) || !slices.Equal(trees, []string{kept.Commit}) || len(tmpObjects) != 0 {
		t.Fatalf("objects %q, trees %q, tmp/objects %q", objects, trees, tmpObjects)
	}
}

func TestCollectRejectsAReferenceItCannotRead(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tree := builtTree(t, s, "content")
	if err := os.WriteFile(filepath.Join(root, "refs", "damaged"), []byte("not a tree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Removing trees without knowing every reference could remove one that is mounted.
	if err := s.Collect(); err == nil {
		t.Fatal("collected with a reference that cannot be read")
	}
	if _, trees, _, _ := contents(t, s); !slices.Equal(trees, []string{tree.Commit}) {
		t.Fatalf("trees %q", trees)
	}
	if _, err := Open(root); err == nil {
		t.Fatal("opened a store with a reference that cannot be read")
	}
}
