package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var (
	testOID    = strings.Repeat("a", 64)
	testCommit = strings.Repeat("1", 40)
)

func openStore(t *testing.T, opts ...Option) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "store"), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestOpen(t *testing.T) {
	root := filepath.Join(t.TempDir(), "a", "store")
	s, err := Open(root + "/")
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"objects/sha256", "trees", "refs", "tmp/objects", "tmp/trees"} {
		if info, err := os.Stat(filepath.Join(root, dir)); err != nil || !info.IsDir() {
			t.Errorf("%s: %v", dir, err)
		}
	}
	if s.root != root {
		t.Errorf("root %q", s.root)
	}
	// Opening an existing store keeps its references.
	tree := Tree{Repository: repositoryID("https://git.example.test/team/models.git"), Commit: testCommit}
	if err := s.AddReference("volume", tree); err != nil {
		t.Fatal(err)
	}
	s.Close()
	again, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if got, err := again.referenced(); err != nil || len(got) != 1 {
		t.Fatalf("%v, %v", got, err)
	}
}

func TestOpenRejects(t *testing.T) {
	if _, err := Open("relative/store"); err == nil {
		t.Error("relative path accepted")
	}
	t.Run("a file where a directory belongs", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "trees"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(root); err == nil {
			t.Fatal("accepted")
		}
	})
	t.Run("a symlink where a directory belongs", func(t *testing.T) {
		root, elsewhere := t.TempDir(), t.TempDir()
		if err := os.Symlink(elsewhere, filepath.Join(root, "refs")); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(root); err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("a store that cannot be written", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root writes to read-only directories")
		}
		root := t.TempDir()
		if _, err := Open(root); err != nil {
			t.Fatal(err)
		}
		tmp := filepath.Join(root, "tmp", "objects")
		if err := os.Chmod(tmp, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			// Without this the test's own cleanup cannot remove the directory.
			if err := os.Chmod(tmp, 0o700); err != nil {
				t.Error(err)
			}
		})
		if _, err := Open(root); err == nil || !strings.Contains(err.Error(), "not writable") {
			t.Fatalf("got %v", err)
		}
	})
}

func TestRepositoryIDAndTreePath(t *testing.T) {
	s := openStore(t)
	a, b := repositoryID("https://git.example.test/team/models.git"), repositoryID("https://git.example.test/team/other.git")
	if len(a) != 64 || a == b || a != repositoryID("https://git.example.test/team/models.git") {
		t.Fatalf("%q %q", a, b)
	}
	path, err := s.TreePath(Tree{Repository: a, Commit: testCommit})
	if err != nil || path != filepath.Join(s.root, "trees", a, testCommit) {
		t.Fatalf("%q, %v", path, err)
	}
	for name, tree := range map[string]Tree{
		"repository is a URL":      {Repository: "https://git.example.test/x.git", Commit: testCommit},
		"repository walks upwards": {Repository: "../" + a[3:], Commit: testCommit},
		"repository empty":         {Commit: testCommit},
		"commit is a branch":       {Repository: a, Commit: "main"},
		"commit abbreviated":       {Repository: a, Commit: testCommit[:12]},
		"commit upper case":        {Repository: a, Commit: strings.Repeat("A", 40)},
		"commit walks upwards":     {Repository: a, Commit: "../../" + testCommit[6:]},
	} {
		if path, err := s.TreePath(tree); err == nil {
			t.Errorf("%s: accepted as %q", name, path)
		}
	}
}

func TestTreeOf(t *testing.T) {
	const url = "https://git.example.test/team/models.git"
	tree, err := TreeOf(url, testCommit)
	if err != nil || tree != (Tree{Repository: repositoryID(url), Commit: testCommit}) {
		t.Fatalf("%+v, %v", tree, err)
	}
	// Ensure fetches into the tree TreeOf names, whichever way the URL is spelled.
	if slash, err := TreeOf(url+"/", testCommit); err != nil || slash != tree {
		t.Fatalf("with a trailing slash: %+v, %v", slash, err)
	}
	if other, err := TreeOf("https://git.example.test/team/other.git", testCommit); err != nil || other.Repository == tree.Repository {
		t.Fatalf("another repository: %+v, %v", other, err)
	}
	for name, bad := range map[string]string{
		"no scheme":   "git.example.test/team/models.git",
		"ssh":         "ssh://git@git.example.test/team/models.git",
		"userinfo":    "https://user:secret@git.example.test/team/models.git",
		"query":       url + "?ref=main",
		"empty":       "",
		"no host":     "https:///models.git",
		"with a tab":  "https://git.example.test/team\t/models.git",
		"unparseable": "https://git.example.test/%zz",
	} {
		_, err := TreeOf(bad, testCommit)
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: the error contains the URL's credential: %v", name, err)
		}
	}
}

func TestUsage(t *testing.T) {
	s := openStore(t)
	if u, err := s.Usage(); err != nil || u != (Usage{}) {
		t.Fatalf("empty store: %+v, %v", u, err)
	}
	putObject(t, s, []byte("first"))
	putObject(t, s, []byte("the second"))
	// A download in progress is not an object yet.
	if err := os.WriteFile(s.Objects().PartialPath(testOID), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	tree, err := TreeOf("https://git.example.test/team/models.git", testCommit)
	if err != nil {
		t.Fatal(err)
	}
	for _, volume := range []string{"volume-1", "volume-2"} {
		if err := s.AddReference(volume, tree); err != nil {
			t.Fatal(err)
		}
	}
	// The tree both volumes wait for has not been fetched.
	want := Usage{Objects: 2, ObjectBytes: int64(len("first") + len("the second")), Volumes: 2}
	if u, err := s.Usage(); err != nil || u != want {
		t.Fatalf("got %+v, %v, want %+v", u, err, want)
	}
	if err := s.RemoveReference("volume-1"); err != nil {
		t.Fatal(err)
	}
	want.Volumes = 1
	if u, err := s.Usage(); err != nil || u != want {
		t.Fatalf("after removing a reference: %+v, %v, want %+v", u, err, want)
	}
}

func TestOpenRejectsANilRecorder(t *testing.T) {
	if s, err := Open(filepath.Join(t.TempDir(), "store"), WithRecorder(nil)); err == nil {
		s.Close()
		t.Fatal("a nil recorder was accepted")
	}
}

func TestObjects(t *testing.T) {
	s := openStore(t)
	objects := s.Objects()
	if objects.Has(testOID) {
		t.Fatal("empty store has the object")
	}
	partial := objects.PartialPath(testOID)
	if filepath.Dir(partial) != filepath.Join(s.root, "tmp", "objects") {
		t.Fatalf("partial path %q", partial)
	}
	if err := objects.Complete(testOID); err == nil {
		t.Fatal("completing an object that was never downloaded succeeded")
	}
	if err := os.WriteFile(partial, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if objects.Has(testOID) {
		t.Fatal("a partial file counts as the object")
	}
	if err := objects.Complete(testOID); err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(s.root, "objects", "sha256", "aa", testOID)
	info, err := os.Stat(final)
	if err != nil || info.Mode().Perm() != 0o444 || info.Size() != 7 {
		t.Fatalf("%v, %v", info, err)
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Fatalf("partial file is still there: %v", err)
	}
	if !objects.Has(testOID) {
		t.Fatal("stored object is not reported")
	}
	for _, bad := range []string{"", "abc", strings.Repeat("A", 64), "../" + testOID[3:]} {
		if objects.Has(bad) {
			t.Errorf("Has(%q) is true", bad)
		}
		if err := objects.Complete(bad); err == nil {
			t.Errorf("Complete(%q) succeeded", bad)
		}
	}
}
