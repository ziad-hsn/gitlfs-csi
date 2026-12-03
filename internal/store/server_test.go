package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/gitproto"
	"github.com/ziad-hsn/gitlfs-csi/internal/lfs"
	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// The tests in this file talk to a real Git server. A missing variable is a failure, not a skip.
func mustEnv(t testing.TB, key string) string {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		t.Fatalf("environment variable %s is required (tests use real servers)", key)
	}
	return v
}

func testRepository(t testing.TB) Repository {
	return Repository{
		GitURL:         mustEnv(t, "LFSCSI_TEST_GIT_URL"),
		GitCredentials: transport.Credentials{Username: mustEnv(t, "LFSCSI_TEST_GIT_USERNAME"), Password: mustEnv(t, "LFSCSI_TEST_GIT_PASSWORD")},
		LFSCredentials: transport.Credentials{Username: mustEnv(t, "LFSCSI_TEST_LFS_USERNAME"), Password: mustEnv(t, "LFSCSI_TEST_LFS_PASSWORD")},
	}
}

// smallCommit is a commit of the test repository that is quick to fetch: one of the commits no
// branch points at.
func smallCommit(t testing.TB) string {
	commit, _, _ := strings.Cut(mustEnv(t, "LFSCSI_TEST_NON_TIP_COMMITS"), ",")
	return commit
}

func testCtx(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// gitRequests counts the fetch requests the store's Git client sends. Every request goes on to
// the real transport unchanged.
type gitRequests struct {
	mu      sync.Mutex
	fetches int
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// watchGit makes the store's Git client report its requests.
func watchGit(s *Store) *gitRequests {
	r := &gitRequests{}
	client := transport.NewHTTPClient(transport.RefuseRedirect)
	next := client.Transport
	client.Transport = roundTripper(func(req *http.Request) (*http.Response, error) {
		// Discovery is a GET; the one POST of a fetch job is the fetch itself.
		if req.Method == http.MethodPost {
			r.mu.Lock()
			r.fetches++
			r.mu.Unlock()
		}
		return next.RoundTrip(req)
	})
	s.gitOptions = []gitproto.Option{gitproto.WithHTTPClient(client)}
	return r
}

func (r *gitRequests) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fetches
}

// fetchLog is a Recorder that keeps the outcome of every fetch.
type fetchLog struct {
	mu       sync.Mutex
	outcomes []error
	took     []time.Duration
}

func (*fetchLog) Received(int) {}
func (*fetchLog) Downloaded()  {}

func (l *fetchLog) FetchDone(took time.Duration, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.outcomes = append(l.outcomes, err)
	l.took = append(l.took, took)
}

// results returns how many fetches succeeded and how many failed.
func (l *fetchLog) results() (succeeded, failed int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, err := range l.outcomes {
		if l.took[i] <= 0 {
			// Counted as neither, so the caller's comparison fails.
			continue
		}
		if err == nil {
			succeeded++
		} else {
			failed++
		}
	}
	return succeeded, failed
}

func TestEnsureFetchesATreeOnce(t *testing.T) {
	var fetches fetchLog
	s := openStore(t, WithRecorder(&fetches))
	requests := watchGit(s)
	repo, commit := testRepository(t), smallCommit(t)

	const callers = 6
	paths, errs := make([]string, callers), make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Go(func() { paths[i], errs[i] = s.Ensure(testCtx(t), repo, commit) })
	}
	wg.Wait()
	for i := range callers {
		if errs[i] != nil || paths[i] != paths[0] {
			t.Fatalf("caller %d: %q, %v", i, paths[i], errs[i])
		}
	}
	if got := requests.count(); got != 1 {
		t.Fatalf("%d fetch requests for %d callers, want 1", got, callers)
	}
	want, err := s.TreePath(Tree{Repository: RepositoryID(strings.TrimSuffix(repo.GitURL, "/")), Commit: commit})
	if err != nil || paths[0] != want {
		t.Fatalf("path %q, want %q (%v)", paths[0], want, err)
	}
	if entries := listing(t, paths[0]); len(entries) == 0 {
		t.Fatal("the tree is empty")
	}

	// The tree is in the store now; asking again contacts nobody.
	if path, err := s.Ensure(testCtx(t), repo, commit); err != nil || path != want {
		t.Fatalf("%q, %v", path, err)
	}
	if got := requests.count(); got != 1 {
		t.Fatalf("%d fetch requests after asking for a stored tree, want 1", got)
	}

	// The one fetch was reported once, and the store counts its tree.
	if succeeded, failed := fetches.results(); succeeded != 1 || failed != 0 {
		t.Fatalf("%d successful and %d failed fetches reported, want 1 and 0", succeeded, failed)
	}
	if u, err := s.Usage(); err != nil || u.Trees != 1 || u.Volumes != 0 {
		t.Fatalf("usage %+v, %v, want one tree and no volume", u, err)
	}
}

// A caller that stops waiting does not stop the fetch; the next caller gets its result.
func TestEnsureGoesOnWhenTheCallerLeaves(t *testing.T) {
	s := openStore(t)
	requests := watchGit(s)
	repo, commit := testRepository(t), smallCommit(t)

	gone, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.Ensure(gone, repo, commit)
	if !errors.Is(err, ErrFetching) || !errors.Is(err, context.Canceled) {
		t.Fatalf("want ErrFetching for the caller that left, got %v", err)
	}
	path, err := s.Ensure(testCtx(t), repo, commit)
	if err != nil {
		t.Fatal(err)
	}
	if entries := listing(t, path); len(entries) == 0 {
		t.Fatal("the tree is empty")
	}
	if got := requests.count(); got != 1 {
		t.Fatalf("%d fetch requests, want 1", got)
	}
}

func TestEnsureReportsAFailedFetch(t *testing.T) {
	var fetches fetchLog
	s := openStore(t, WithRecorder(&fetches))
	requests := watchGit(s)
	repo, unknown := testRepository(t), strings.Repeat("ab", 20)
	tree := Tree{Repository: RepositoryID(repo.GitURL), Commit: unknown}

	// The caller that waits gets the error, and the next call starts over.
	_, first := s.Ensure(testCtx(t), repo, unknown)
	if first == nil || errors.Is(first, ErrFetching) {
		t.Fatalf("want the fetch's own error, got %v", first)
	}
	if server, ok := errors.AsType[*ServerError](first); !ok || server.Server != "Git" || !errors.Is(first, gitproto.ErrNotOurRef) {
		t.Fatalf("want an error of the Git server for a commit it does not have, got %v", first)
	}
	if _, err := s.Ensure(testCtx(t), repo, unknown); err == nil || requests.count() != 2 {
		t.Fatalf("second call: %v after %d fetch requests, want an error after 2", err, requests.count())
	}

	// When nobody waits, the error is kept for the next call, which does not fetch.
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Ensure(gone, repo, unknown); !errors.Is(err, ErrFetching) {
		t.Fatalf("got %v", err)
	}
	s.mu.Lock()
	running := s.jobs[tree]
	s.mu.Unlock()
	if running == nil {
		t.Fatal("no job in the table")
	}
	select {
	case <-running.done:
	case <-testCtx(t).Done():
		t.Fatal("the job did not end")
	}
	if got := requests.count(); got != 3 {
		t.Fatalf("%d fetch requests, want 3", got)
	}
	_, kept := s.Ensure(testCtx(t), repo, unknown)
	if kept == nil || kept.Error() != first.Error() || requests.count() != 3 {
		t.Fatalf("want the kept error without a new fetch, got %v after %d fetch requests", kept, requests.count())
	}
	if _, err := s.Ensure(testCtx(t), repo, unknown); err == nil || requests.count() != 4 {
		t.Fatalf("the call after the report: %v after %d fetch requests, want an error after 4", err, requests.count())
	}

	path, err := s.TreePath(tree)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("a tree exists for the unknown commit: %v", err)
	}
	// Every fetch that ran was reported as failed: one per request to the server.
	if succeeded, failed := fetches.results(); succeeded != 0 || failed != requests.count() {
		t.Fatalf("%d successful and %d failed fetches reported for %d fetch requests", succeeded, failed, requests.count())
	}
}

// storedObjects maps each stored object to its inode number and modification time, which
// change if the object is downloaded again.
func storedObjects(t *testing.T, s *Store) map[string]string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(s.root, "objects", "sha256", "*", "*"))
	if err != nil {
		t.Fatal(err)
	}
	objects := map[string]string{}
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		objects[filepath.Base(path)] = fmt.Sprintf("%d %s", info.Sys().(*syscall.Stat_t).Ino, info.ModTime())
	}
	return objects
}

// largestPartial returns the size of the largest partial download in the store.
func largestPartial(t *testing.T, s *Store) int64 {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(s.root, "tmp", "objects"))
	if err != nil {
		t.Fatal(err)
	}
	var largest int64
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.Size() > largest {
			largest = info.Size()
		}
	}
	return largest
}

// checkManifest compares the files of a tree with the sha256sum manifest in it, in both
// directions, and returns the number of files and their total size.
func checkManifest(t *testing.T, tree, manifest string) (files int, size int64) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(tree, filepath.FromSlash(manifest)))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(filepath.Join(tree, filepath.FromSlash(manifest)))
	listed := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		sum, rel, ok := strings.Cut(line, "  ")
		if !ok {
			t.Fatalf("malformed manifest line %q", line)
		}
		listed[rel] = true
		f, err := os.Open(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			t.Errorf("%s is in the manifest: %v", rel, err)
			continue
		}
		h := sha256.New()
		n, err := io.Copy(h, f)
		f.Close()
		if err != nil {
			t.Errorf("%s: %v", rel, err)
			continue
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != sum {
			t.Errorf("%s has sha256 %s, the manifest says %s", rel, got[:8], sum[:8])
		}
		files++
		size += n
	}
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if rel = filepath.ToSlash(rel); !listed[rel] && filepath.Join(dir, rel) != filepath.Join(tree, filepath.FromSlash(manifest)) {
			t.Errorf("%s is in the tree but not in the manifest", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files, size
}

// TestEnsureTheWholeCommit fetches the test commit with all its LFS objects through the store.
// Two volumes ask for the tree, the store is closed in the middle of the download, and a new
// one on the same directory finishes it. The objects need room, so the test runs only when
// LFSCSI_TEST_ALL_OBJECTS_DIR names a directory to work in; it removes what it wrote.
func TestEnsureTheWholeCommit(t *testing.T) {
	parent := os.Getenv("LFSCSI_TEST_ALL_OBJECTS_DIR")
	if parent == "" {
		t.Skip("LFSCSI_TEST_ALL_OBJECTS_DIR is not set")
	}
	root, err := os.MkdirTemp(parent, "store-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	repo, commit, manifest := testRepository(t), mustEnv(t, "LFSCSI_TEST_COMMIT"), mustEnv(t, "LFSCSI_TEST_MANIFEST")
	gitURL, err := transport.BaseURL(repo.GitURL)
	if err != nil {
		t.Fatal(err)
	}
	tree := Tree{Repository: RepositoryID(gitURL), Commit: commit}

	// The first store: two volumes want the tree and stop waiting; the fetch goes on until the
	// store is closed in the middle of the download.
	first, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	first.lfsOptions = []lfs.Option{lfs.WithConcurrency(2)}
	firstRequests := watchGit(first)
	mustAdd(t, first, "volume-a", tree)
	mustAdd(t, first, "volume-b", tree)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if _, err := first.Ensure(ctx, repo, commit); !errors.Is(err, ErrFetching) {
				t.Errorf("want ErrFetching for a caller that waits 20 s, got %v", err)
			}
		})
	}
	wg.Wait()
	if got := firstRequests.count(); got != 1 {
		t.Fatalf("%d fetch requests for two callers, want 1", got)
	}
	deadline := time.Now().Add(30 * time.Minute)
	for len(storedObjects(t, first)) == 0 || largestPartial(t, first) < 32<<20 {
		if time.Now().After(deadline) {
			t.Fatal("no object and no sizeable partial download after 30 minutes")
		}
		time.Sleep(time.Second)
	}
	first.Close()
	before, partial := storedObjects(t, first), largestPartial(t, first)
	if _, err := os.Lstat(filepath.Join(root, "trees", tree.Repository, commit)); !os.IsNotExist(err) {
		t.Fatalf("the tree exists after the interrupted fetch: %v", err)
	}

	// The second store continues: nothing that was complete is downloaded again.
	second, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	second.lfsOptions = []lfs.Option{lfs.WithConcurrency(2)}
	secondRequests := watchGit(second)
	if kept := storedObjects(t, second); len(kept) != len(before) || largestPartial(t, second) != partial {
		t.Fatalf("opening the store changed the downloads: %d objects before, %d after", len(before), len(kept))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	start := time.Now()
	path, err := second.Ensure(ctx, repo, commit)
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	after := storedObjects(t, second)
	for oid, state := range before {
		if after[oid] != state {
			t.Errorf("object %s was downloaded again", oid[:8])
		}
	}
	if got := secondRequests.count(); got != 1 {
		t.Fatalf("%d fetch requests in the second store, want 1", got)
	}
	files, size := checkManifest(t, path, manifest)
	t.Logf("closed with %d objects complete and a partial download of %d bytes; the second store finished %d objects in %s; %d files of %d bytes match the manifest",
		len(before), partial, len(after), elapsed.Round(time.Second), files, size)

	// With both volumes gone, nothing is left.
	mustRemove(t, second, "volume-a")
	mustRemove(t, second, "volume-b")
	collect(t, second)
	if objects, trees, tmpObjects, tmpTrees := contents(t, second); len(objects)+len(trees)+len(tmpObjects)+len(tmpTrees) != 0 {
		t.Fatalf("after the last volume: %d objects, %d trees, %d partial downloads, %d builds", len(objects), len(trees), len(tmpObjects), len(tmpTrees))
	}
}
