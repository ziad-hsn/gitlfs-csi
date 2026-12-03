package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/gitproto"
	"github.com/ziad-hsn/gitlfs-csi/internal/lfs"
	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// ErrFetching is wrapped by the error Ensure returns when its caller stops waiting while the
// fetch of the tree is still running.
var ErrFetching = errors.New("the tree is still being fetched")

// Repository is what the store needs to fetch from a repository.
type Repository struct {
	// GitURL is the repository's smart HTTP URL.
	GitURL         string
	GitCredentials transport.Credentials
	// LFSURL is the LFS endpoint an administrator configured. When it is empty the endpoint
	// comes from the repository, see lfs.ResolveEndpoint.
	LFSURL         string
	LFSCredentials transport.Credentials
}

// TreeOf names the tree of a commit of the repository with the given Git URL, the tree Ensure
// fetches for them. Spellings of one URL that differ only in a trailing slash name one tree.
func TreeOf(gitURL, commit string) (Tree, error) {
	base, err := baseURL(gitURL)
	if err != nil {
		return Tree{}, err
	}
	return Tree{Repository: RepositoryID(base), Commit: commit}, nil
}

// baseURL returns a Git URL in the form the store names repositories by.
func baseURL(gitURL string) (string, error) {
	base, err := transport.BaseURL(gitURL)
	if err != nil {
		return "", fmt.Errorf("store: git URL: %w", err)
	}
	return base, nil
}

// ServerError is the failure of a fetch in an exchange with one of the two servers. Its text can
// contain what the server sent.
type ServerError struct {
	// Server is "Git" or "LFS".
	Server string
	Err    error
}

func (e *ServerError) Error() string { return e.Server + " server: " + e.Err.Error() }

func (e *ServerError) Unwrap() error { return e.Err }

// job is one fetch of a tree. err may be read once done is closed.
type job struct {
	done chan struct{}
	err  error
}

// Ensure returns the directory of the tree of commit in repo once that tree is complete.
//
// If the tree is not in the store, Ensure starts its fetch, or joins the one that is running:
// there is one fetch per tree. The fetch does not belong to the caller. When ctx ends first,
// Ensure returns an error that wraps ErrFetching and the fetch goes on; a later call joins it.
// A fetch that failed gives its error to the callers waiting for it, or keeps it for the next
// call if nobody was waiting. The call after that starts a new fetch.
func (s *Store) Ensure(ctx context.Context, repo Repository, commit string) (string, error) {
	gitURL, err := baseURL(repo.GitURL)
	if err != nil {
		return "", err
	}
	repo.GitURL = gitURL
	tree := Tree{Repository: RepositoryID(gitURL), Commit: commit}
	path, err := s.TreePath(tree)
	if err != nil {
		return "", err
	}

	s.mu.Lock()
	j := s.jobs[tree]
	if j == nil {
		if _, err := os.Lstat(path); err == nil {
			s.mu.Unlock()
			return path, nil
		}
		j = &job{done: make(chan struct{})}
		s.jobs[tree] = j
		s.wg.Go(func() { s.run(j, tree, repo) })
	}
	s.mu.Unlock()

	select {
	case <-j.done:
	case <-ctx.Done():
		return "", fmt.Errorf("%w (commit %s): %w", ErrFetching, commit, context.Cause(ctx))
	}
	if j.err != nil {
		// Reported now; the next call may start over.
		s.forget(tree, j)
		return "", j.err
	}
	return path, nil
}

// run executes a job and publishes its result.
func (s *Store) run(j *job, tree Tree, repo Repository) {
	start := time.Now()
	j.err = s.fetch(s.ctx, tree, repo)
	s.recorder.FetchDone(time.Since(start), j.err)
	if j.err == nil {
		// The tree is on disk now and needs no job to be found.
		s.forget(tree, j)
	}
	close(j.done)
}

// forget removes a job from the table, unless a newer one has taken its place.
func (s *Store) forget(tree Tree, j *job) {
	s.mu.Lock()
	if s.jobs[tree] == j {
		delete(s.jobs, tree)
	}
	s.mu.Unlock()
}

// fetch brings one tree into the store: the commit's tree from the Git server, the LFS objects
// it points to from the LFS server, and the tree directory built from both.
func (s *Store) fetch(ctx context.Context, tree Tree, repo Repository) error {
	build, objects, endpoint, err := s.fetchGit(ctx, tree, repo)
	if err != nil {
		return err
	}
	defer build.discard()
	if len(objects) > 0 {
		options := append([]lfs.Option{lfs.WithProgress(s.recorder)}, s.lfsOptions...)
		client, err := lfs.NewClient(endpoint, repo.LFSCredentials, options...)
		if err != nil {
			return err
		}
		if err := client.Fetch(ctx, objects, s.Objects()); err != nil {
			return &ServerError{Server: "LFS", Err: err}
		}
	}
	return build.finish()
}

// fetchGit fetches the commit's tree and writes what Git itself stores into a tree build. It
// returns the build, the LFS objects the tree still needs and the endpoint to get them from.
// The snapshot lives only in this function: it holds every file of the commit in memory, and
// the LFS download that follows can take long.
func (s *Store) fetchGit(ctx context.Context, tree Tree, repo Repository) (*treeBuild, []lfs.Object, string, error) {
	git, err := gitproto.NewClient(repo.GitURL, repo.GitCredentials, s.gitOptions...)
	if err != nil {
		return nil, nil, "", err
	}
	caps, err := git.Discover(ctx)
	if err != nil {
		return nil, nil, "", &ServerError{Server: "Git", Err: err}
	}
	snap, err := git.FetchSnapshot(ctx, caps, tree.Commit, s.limits)
	if err != nil {
		return nil, nil, "", &ServerError{Server: "Git", Err: err}
	}
	if err := s.checkSpace(snap); err != nil {
		return nil, nil, "", err
	}
	objects := lfsObjects(snap)
	var endpoint string
	if len(objects) > 0 {
		config, found, err := snap.PlainFile(lfs.ConfigFile, lfs.MaxConfigFileSize)
		if err != nil {
			return nil, nil, "", err
		}
		if !found {
			config = nil
		}
		if endpoint, err = lfs.ResolveEndpoint(repo.LFSURL, config, repo.GitURL); err != nil {
			return nil, nil, "", err
		}
	}
	build, err := s.startTree(tree, snap)
	if err != nil {
		return nil, nil, "", err
	}
	return build, objects, endpoint, nil
}

// lfsObjects returns the LFS objects a snapshot points to, each once.
func lfsObjects(snap *gitproto.Snapshot) []lfs.Object {
	seen := map[string]struct{}{}
	var objects []lfs.Object
	for i := range snap.Entries {
		p := snap.Entries[i].Pointer
		if p == nil {
			continue
		}
		if _, dup := seen[p.OID]; dup {
			continue
		}
		seen[p.OID] = struct{}{}
		objects = append(objects, lfs.Object{OID: p.OID, Size: p.Size})
	}
	return objects
}
