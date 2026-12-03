package store

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/gitproto"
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

func TestEnsureFetchesATreeOnce(t *testing.T) {
	s := openStore(t)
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
	s := openStore(t)
	requests := watchGit(s)
	repo, unknown := testRepository(t), strings.Repeat("ab", 20)
	tree := Tree{Repository: RepositoryID(repo.GitURL), Commit: unknown}

	// The caller that waits gets the error, and the next call starts over.
	_, first := s.Ensure(testCtx(t), repo, unknown)
	if first == nil || errors.Is(first, ErrFetching) {
		t.Fatalf("want the fetch's own error, got %v", first)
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
}
