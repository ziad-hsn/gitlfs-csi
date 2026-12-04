// Package volumes keeps the files of the volumes that are in use on the node: one clone per
// volume, made when the volume is first needed and removed when nothing uses it any more.
//
// Layout below the root directory:
//
//	volumes/<volume>/tree        the files of the volume's commit
//	refs/<volume>/<target>       one empty file per place the volume is published at
//	tmp/                         clones that are running, and directories being removed
//
// <volume> is the SHA-256 of the volume id and <target> the SHA-256 of the target path: both
// are opaque strings, and hashing makes any of them a safe file name.
package volumes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/askpass"
	"github.com/ziad-hsn/gitlfs-csi/internal/git"
)

const (
	volumesDir = "volumes"
	refsDir    = "refs"
	tmpDir     = "tmp"
	treeName   = "tree"

	// Searchable by the user git runs as, and by the users of the pods that read a tree.
	dirMode = 0o755
)

// ErrCloning is wrapped by the error Ensure returns when its caller stops waiting while the
// clone of the volume is still running.
var ErrCloning = errors.New("the volume is still being cloned")

// Source says what a volume's files are.
type Source struct {
	// URL is the repository's http or https URL.
	URL string
	// Commit, Branch and Tag name what is checked out; see git.Request.
	Commit, Branch, Tag string
	// LFSURL is the LFS endpoint, when it is not the one the repository names.
	LFSURL string
	// Credentials are what the Git and LFS servers may get when they ask; see git.Request.
	Credentials []askpass.Credential
	// NoProgress is how long the clone may make no progress. Zero keeps the default.
	NoProgress time.Duration
}

// Cloner clones one commit; *git.Runner is one.
type Cloner interface {
	Clone(ctx context.Context, req git.Request) (string, error)
}

// Recorder is told about every clone that has ended. It is called from several goroutines.
type Recorder interface {
	CloneDone(took time.Duration, err error)
}

type noRecorder struct{}

func (noRecorder) CloneDone(time.Duration, error) {}

// Option configures a Store.
type Option func(*Store)

// WithRecorder makes the store report its clones.
func WithRecorder(r Recorder) Option { return func(s *Store) { s.recorder = r } }

// Store is the directory of the node's volumes. It is safe for concurrent use.
type Store struct {
	root     string
	cloner   Cloner
	recorder Recorder

	// Clones run under ctx, not under the context of the call that started them, and Close
	// ends them.
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// mu guards jobs and every change below refs and volumes.
	mu sync.Mutex
	// jobs holds the clones that are running and those that failed and have not been reported
	// to a caller yet, by volume.
	jobs map[string]*job
}

// job is one clone. err may be read once done is closed.
type job struct {
	done   chan struct{}
	cancel context.CancelFunc
	err    error
}

// Open prepares the store in root, an absolute path. It removes what a previous run left
// unfinished and the volumes nothing refers to.
func Open(root string, cloner Cloner, opts ...Option) (*Store, error) {
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("volumes: store path %q is not absolute", root)
	}
	root = filepath.Clean(root)
	for _, dir := range []string{"", volumesDir, refsDir, tmpDir} {
		path := filepath.Join(root, dir)
		if err := os.MkdirAll(path, dirMode); err != nil {
			return nil, fmt.Errorf("volumes: %w", err)
		}
		// The mode given to MkdirAll went through the process umask.
		if err := os.Chmod(path, dirMode); err != nil {
			return nil, fmt.Errorf("volumes: %w", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Store{root: root, cloner: cloner, recorder: noRecorder{}, ctx: ctx, cancel: cancel, jobs: map[string]*job{}}
	for _, o := range opts {
		o(s)
	}
	if err := s.collect(); err != nil {
		cancel()
		return nil, err
	}
	return s, nil
}

// Close stops the clones that are running and waits for them to end.
func (s *Store) Close() {
	s.cancel()
	s.wg.Wait()
}

// CheckWritable fails when a file cannot be created in the store.
func (s *Store) CheckWritable() error {
	f, err := os.CreateTemp(filepath.Join(s.root, tmpDir), "probe-")
	if err != nil {
		return fmt.Errorf("volumes: the store is not writable: %w", err)
	}
	return errors.Join(f.Close(), os.Remove(f.Name()))
}

// Usage is what the store holds.
type Usage struct {
	// Volumes is the number of volumes whose files are on the node.
	Volumes int
}

// Usage counts what the store holds.
func (s *Store) Usage() (Usage, error) {
	entries, err := os.ReadDir(filepath.Join(s.root, volumesDir))
	if err != nil {
		return Usage{}, fmt.Errorf("volumes: %w", err)
	}
	return Usage{Volumes: len(entries)}, nil
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (s *Store) treePath(key string) string {
	return filepath.Join(s.root, volumesDir, key, treeName)
}

// Tree returns the directory with a volume's files, if they are all there.
func (s *Store) Tree(volumeID string) (string, bool) {
	tree := s.treePath(digest(volumeID))
	_, err := os.Lstat(tree)
	return tree, err == nil
}

// AddReference records that the volume is, or is about to be, published at target. A volume
// with a reference is kept.
func (s *Store) AddReference(volumeID, target string) error {
	dir := filepath.Join(s.root, refsDir, digest(volumeID))
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("volumes: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, digest(target)), os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("volumes: %w", err)
	}
	return f.Close()
}

// RemoveReference removes the record that the volume is published at target. When it was the
// volume's last, the volume's files are removed and a clone of it that is running is stopped.
// Removing a reference that does not exist is not an error.
func (s *Store) RemoveReference(volumeID, target string) error {
	key := digest(volumeID)
	dir := filepath.Join(s.root, refsDir, key)

	s.mu.Lock()
	if err := os.Remove(filepath.Join(dir, digest(target))); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.mu.Unlock()
		return fmt.Errorf("volumes: %w", err)
	}
	// Removing the directory succeeds only when no reference is left.
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.mu.Unlock()
		if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
			return nil
		}
		return fmt.Errorf("volumes: %w", err)
	}
	if j := s.jobs[key]; j != nil {
		j.cancel()
	}
	doomed, err := s.detach(key)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if doomed != "" {
		if err := os.RemoveAll(doomed); err != nil {
			return fmt.Errorf("volumes: %w", err)
		}
	}
	return nil
}

// detach moves a volume's directory out of the way, so that it is gone in one step, and
// returns where it is now; "" when the volume has no directory. The caller holds mu and removes
// the directory afterwards.
func (s *Store) detach(key string) (string, error) {
	doomed, err := os.MkdirTemp(filepath.Join(s.root, tmpDir), "removed-")
	if err != nil {
		return "", fmt.Errorf("volumes: %w", err)
	}
	err = os.Rename(filepath.Join(s.root, volumesDir, key), filepath.Join(doomed, key))
	if errors.Is(err, os.ErrNotExist) {
		return "", os.Remove(doomed)
	}
	if err != nil {
		os.Remove(doomed)
		return "", fmt.Errorf("volumes: %w", err)
	}
	return doomed, nil
}

// Ensure returns the directory with the volume's files once they are all there.
//
// If they are not, Ensure starts the clone or joins the one that is running: there is one
// clone per volume. The clone does not belong to the caller. When ctx ends first, Ensure
// returns an error that wraps ErrCloning and the clone goes on; a later call joins it. A clone
// that failed gives its error to the callers waiting for it, or keeps it for the next call if
// nobody was waiting. The call after that starts a new clone.
func (s *Store) Ensure(ctx context.Context, volumeID string, src Source) (string, error) {
	key := digest(volumeID)
	tree := s.treePath(key)

	s.mu.Lock()
	j := s.jobs[key]
	if j == nil {
		if _, err := os.Lstat(tree); err == nil {
			s.mu.Unlock()
			return tree, nil
		}
		cloneCtx, cancel := context.WithCancel(s.ctx)
		j = &job{done: make(chan struct{}), cancel: cancel}
		s.jobs[key] = j
		s.wg.Go(func() { s.run(cloneCtx, j, key, src) })
	}
	s.mu.Unlock()

	select {
	case <-j.done:
	case <-ctx.Done():
		return "", fmt.Errorf("%w: %w", ErrCloning, context.Cause(ctx))
	}
	if j.err != nil {
		// Reported now; the next call may start over.
		s.forget(key, j)
		return "", j.err
	}
	return tree, nil
}

// run executes a clone and publishes its result.
func (s *Store) run(ctx context.Context, j *job, key string, src Source) {
	defer j.cancel()
	start := time.Now()
	j.err = s.clone(ctx, key, src)
	s.recorder.CloneDone(time.Since(start), j.err)
	if j.err == nil {
		// The files are on disk now and need no job to be found.
		s.forget(key, j)
	}
	close(j.done)
}

// forget removes a job from the table, unless a newer one has taken its place.
func (s *Store) forget(key string, j *job) {
	s.mu.Lock()
	if s.jobs[key] == j {
		delete(s.jobs, key)
	}
	s.mu.Unlock()
}

// clone fills a directory under tmp and moves it to its place in one rename, so that a
// volume's files are either all there or absent.
func (s *Store) clone(ctx context.Context, key string, src Source) error {
	work, err := os.MkdirTemp(filepath.Join(s.root, tmpDir), key+"-")
	if err != nil {
		return fmt.Errorf("volumes: %w", err)
	}
	defer os.RemoveAll(work)
	volume := filepath.Join(work, "volume")
	// MkdirTemp makes a directory only its owner can enter; git may run as another user.
	if err := errors.Join(os.Chmod(work, dirMode), os.Mkdir(volume, dirMode), os.Chmod(volume, dirMode)); err != nil {
		return fmt.Errorf("volumes: %w", err)
	}
	_, err = s.cloner.Clone(ctx, git.Request{
		URL: src.URL, Commit: src.Commit, Branch: src.Branch, Tag: src.Tag, LFSURL: src.LFSURL,
		Tree: filepath.Join(volume, treeName), Scratch: filepath.Join(work, "scratch"),
		Credentials: src.Credentials, NoProgress: src.NoProgress,
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// The last reference may have gone while the clone ran.
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if err := os.Rename(volume, filepath.Join(s.root, volumesDir, key)); err != nil {
		return fmt.Errorf("volumes: %w", err)
	}
	return nil
}

// collect empties tmp and removes the volumes nothing refers to. It runs when the store is
// opened, before anything else uses it.
func (s *Store) collect() error {
	tmp := filepath.Join(s.root, tmpDir)
	leftovers, err := os.ReadDir(tmp)
	if err != nil {
		return fmt.Errorf("volumes: %w", err)
	}
	for _, e := range leftovers {
		if err := os.RemoveAll(filepath.Join(tmp, e.Name())); err != nil {
			return fmt.Errorf("volumes: %w", err)
		}
	}
	volumes, err := os.ReadDir(filepath.Join(s.root, volumesDir))
	if err != nil {
		return fmt.Errorf("volumes: %w", err)
	}
	for _, v := range volumes {
		refs, err := os.ReadDir(filepath.Join(s.root, refsDir, v.Name()))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("volumes: %w", err)
		}
		if len(refs) > 0 {
			continue
		}
		if err := os.RemoveAll(filepath.Join(s.root, volumesDir, v.Name())); err != nil {
			return fmt.Errorf("volumes: %w", err)
		}
	}
	return nil
}
