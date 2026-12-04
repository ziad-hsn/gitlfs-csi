// Package store is the node's store: LFS objects named by their SHA-256, one complete tree per
// repository and commit, and the references that keep trees alive.
//
// Layout, all on one filesystem because trees are hard links to objects:
//
//	objects/sha256/<aa>/<oid>    LFS objects, read-only
//	trees/<repository>/<commit>  one complete tree per repository and commit
//	refs/<volume>                the tree a published volume uses
//	tmp/objects/<oid>.partial    downloads in progress
//	tmp/trees/                   trees being built
//
// <repository> is the SHA-256 of the repository's Git URL and <volume> the SHA-256 of the volume
// id. Objects are shared between repositories; trees are not, so a tree exists only after a
// fetch from the repository it belongs to.
package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/gitproto"
	"github.com/ziad-hsn/gitlfs-csi/internal/lfs"
)

const (
	objectsDir    = "objects/sha256"
	treesDir      = "trees"
	refsDir       = "refs"
	tmpObjectsDir = "tmp/objects"
	tmpTreesDir   = "tmp/trees"

	dirMode    = 0o755
	objectMode = 0o444
)

var (
	commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	oidPattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Store is a store directory. It is safe for concurrent use.
type Store struct {
	root string

	// Fetch jobs run under ctx, not under the context of the call that started them, and Close
	// ends them.
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu sync.Mutex
	// jobs holds the fetches that are running and those that failed and have not been reported
	// to a caller yet.
	jobs map[Tree]*job
	// downloads holds one lock per object that is being downloaded.
	downloads map[string]*objectLock

	// Settings of the clients a fetch creates.
	gitOptions []gitproto.Option
	lfsOptions []lfs.Option
	limits     gitproto.SnapshotLimits

	recorder Recorder
}

// Recorder receives what the store's fetches do. Its methods are called from several goroutines
// at the same time.
type Recorder interface {
	// The LFS downloads of every fetch report to it.
	lfs.Progress
	// FetchDone is called when the fetch of a tree has ended, with how long it took and the
	// error it failed with, if any.
	FetchDone(took time.Duration, err error)
}

// noRecorder is the Recorder of a store that reports to nobody.
type noRecorder struct{}

func (noRecorder) Received(int)                   {}
func (noRecorder) Downloaded()                    {}
func (noRecorder) FetchDone(time.Duration, error) {}

// Option configures a store.
type Option func(*Store)

// WithRecorder makes the store report its fetches.
func WithRecorder(r Recorder) Option { return func(s *Store) { s.recorder = r } }

// WithLFSOptions sets options of the LFS client that every fetch creates, such as how many
// objects it downloads at the same time.
func WithLFSOptions(opts ...lfs.Option) Option {
	return func(s *Store) { s.lfsOptions = append(s.lfsOptions, opts...) }
}

// Open prepares the store in root, an absolute path, and creates the directories it lacks. The
// directories must be real directories on one filesystem.
func Open(root string, opts ...Option) (*Store, error) {
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("store path %q is not absolute", root)
	}
	root = filepath.Clean(root)
	var device uint64
	for i, dir := range []string{"", objectsDir, treesDir, refsDir, tmpObjectsDir, tmpTreesDir} {
		path := filepath.Join(root, dir)
		if err := os.MkdirAll(path, dirMode); err != nil {
			return nil, fmt.Errorf("store: %w", err)
		}
		info, err := os.Lstat(path)
		if err != nil {
			return nil, fmt.Errorf("store: %w", err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("store: %s is not a directory", path)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return nil, fmt.Errorf("store: no device number for %s", path)
		}
		if i == 0 {
			device = stat.Dev
		} else if stat.Dev != device {
			return nil, fmt.Errorf("store: %s is on another filesystem than %s; hard links need one", path, root)
		}
	}
	s := &Store{root: root, jobs: map[Tree]*job{}, downloads: map[string]*objectLock{}, recorder: noRecorder{}}
	for _, o := range opts {
		o(s)
	}
	if s.recorder == nil {
		return nil, errors.New("store: recorder must not be nil")
	}
	if err := s.CheckWritable(); err != nil {
		return nil, err
	}
	// The store keeps no state outside its directory. What an earlier process left half done is
	// sorted out here: half-built trees go, and downloads stay if a volume still waits for them.
	if err := s.Collect(); err != nil {
		return nil, err
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	return s, nil
}

// Close stops the running fetches and waits for them. Partial downloads stay on disk, and a
// fetch for the same tree continues them.
func (s *Store) Close() {
	s.cancel()
	s.wg.Wait()
}

// CheckWritable creates and removes a file in the store.
func (s *Store) CheckWritable() error {
	// Collect empties the directory the file is created in.
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.CreateTemp(filepath.Join(s.root, tmpObjectsDir), "probe-")
	if err != nil {
		return fmt.Errorf("store is not writable: %w", err)
	}
	name := f.Name()
	if err := errors.Join(f.Close(), os.Remove(name)); err != nil {
		return fmt.Errorf("store is not writable: %w", err)
	}
	return nil
}

// Tree names one tree: a commit of a repository.
type Tree struct {
	// Repository is the id RepositoryID returns.
	Repository string
	// Commit is the full commit id.
	Commit string
}

// RepositoryID returns the name a repository has in the store: the SHA-256 of its Git URL.
func RepositoryID(gitURL string) string { return digest(gitURL) }

// digest returns the SHA-256 of s in hex, a name that is safe as a path component.
func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (t Tree) validate() error {
	if !oidPattern.MatchString(t.Repository) {
		return fmt.Errorf("store: %q is not a repository id", t.Repository)
	}
	if !commitPattern.MatchString(t.Commit) {
		return fmt.Errorf("store: %q is not a 40-hex commit id", t.Commit)
	}
	return nil
}

// TreePath returns the directory of a tree. The directory exists only once the tree is complete.
func (s *Store) TreePath(t Tree) (string, error) {
	if err := t.validate(); err != nil {
		return "", err
	}
	return filepath.Join(s.root, treesDir, t.Repository, t.Commit), nil
}

// objectPath returns the path of a stored object. oid must have been validated.
func (s *Store) objectPath(oid string) string {
	return filepath.Join(s.root, objectsDir, oid[:2], oid)
}

// Objects returns the store's object directory, the sink for downloads.
func (s *Store) Objects() *Objects { return &Objects{store: s} }

// Objects is the store's object directory.
type Objects struct {
	store *Store
}

var _ lfs.Sink = (*Objects)(nil)

// objectLock is held by the one fetch that downloads an object. waiting counts the fetches that
// hold it or wait for it, so that the entry can go when nobody is left.
type objectLock struct {
	held    chan struct{}
	waiting int
}

// Lock waits until no other fetch downloads the object, then keeps the others out until the
// returned function is called.
func (o *Objects) Lock(ctx context.Context, oid string) (func(), error) {
	s := o.store
	s.mu.Lock()
	l := s.downloads[oid]
	if l == nil {
		l = &objectLock{held: make(chan struct{}, 1)}
		s.downloads[oid] = l
	}
	l.waiting++
	s.mu.Unlock()

	leave := func() {
		s.mu.Lock()
		if l.waiting--; l.waiting == 0 {
			delete(s.downloads, oid)
		}
		s.mu.Unlock()
	}
	select {
	case l.held <- struct{}{}:
		return func() { <-l.held; leave() }, nil
	case <-ctx.Done():
		leave()
		return nil, context.Cause(ctx)
	}
}

// Has reports whether the store holds the object.
func (o *Objects) Has(oid string) bool {
	if !oidPattern.MatchString(oid) {
		return false
	}
	info, err := os.Lstat(o.store.objectPath(oid))
	return err == nil && info.Mode().IsRegular()
}

// PartialPath returns the file a download of the object writes to.
func (o *Objects) PartialPath(oid string) string {
	return filepath.Join(o.store.root, tmpObjectsDir, oid+".partial")
}

// Complete moves a finished, verified download into the object directory and makes it
// read-only.
func (o *Objects) Complete(oid string) error {
	if !oidPattern.MatchString(oid) {
		return fmt.Errorf("store: %q is not an object id", oid)
	}
	partial, final := o.PartialPath(oid), o.store.objectPath(oid)
	if err := os.Chmod(partial, objectMode); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(final), dirMode); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if err := os.Rename(partial, final); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	return syncDir(filepath.Dir(final))
}

// syncDir flushes a directory, so that a rename into it survives a crash.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if err := errors.Join(d.Sync(), d.Close()); err != nil {
		return fmt.Errorf("store: syncing %s: %w", dir, err)
	}
	return nil
}
