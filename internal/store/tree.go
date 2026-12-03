package store

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/ziad-hsn/gitlfs-csi/internal/gitproto"
)

const (
	fileMode       = 0o444
	executableMode = 0o555
)

// treeBuild is a tree under construction in tmp/trees. A tree is built in two steps with the
// LFS download between them: startTree writes everything the snapshot holds, so the snapshot
// can be dropped, and finish links the objects in and moves the tree to its place in one
// rename. A tree is therefore either complete or absent.
type treeBuild struct {
	store *Store
	// dir is the build directory and final the tree's place.
	dir, final string
	dirs       map[string]struct{}
	lfsFiles   []lfsFile
}

// lfsFile is a file of the tree whose content is an LFS object.
type lfsFile struct {
	path       string
	oid        string
	size       int64
	executable bool
}

// startTree creates the build directory of a tree and writes the files and symlinks stored in
// Git. It keeps nothing of snap. The caller ends the build with finish or discard.
func (s *Store) startTree(t Tree, snap *gitproto.Snapshot) (*treeBuild, error) {
	final, err := s.TreePath(t)
	if err != nil {
		return nil, err
	}
	if snap.Commit != t.Commit {
		return nil, fmt.Errorf("store: snapshot is of commit %s, not %s", snap.Commit, t.Commit)
	}
	if _, err := os.Lstat(final); err == nil {
		return nil, fmt.Errorf("store: the tree of commit %s already exists", t.Commit)
	}
	dir, err := os.MkdirTemp(filepath.Join(s.root, tmpTreesDir), t.Commit+"-")
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	b := &treeBuild{store: s, dir: dir, final: final, dirs: map[string]struct{}{dir: {}}}
	for i := range snap.Entries {
		e := &snap.Entries[i]
		path, err := b.place(e.Path)
		if err == nil {
			err = b.write(e, path)
		}
		if err != nil {
			b.discard()
			return nil, fmt.Errorf("store: tree entry %q: %w", e.Path, err)
		}
	}
	return b, nil
}

// place returns the path of a tree entry in the build directory and creates its directories.
func (b *treeBuild) place(entry string) (string, error) {
	path := filepath.Join(b.dir, filepath.FromSlash(entry))
	for dir := filepath.Dir(path); dir != b.dir; dir = filepath.Dir(dir) {
		if _, known := b.dirs[dir]; known {
			break
		}
		b.dirs[dir] = struct{}{}
	}
	return path, os.MkdirAll(filepath.Dir(path), dirMode)
}

// write creates a symlink or a file stored in Git; an LFS file is noted for finish.
func (b *treeBuild) write(e *gitproto.Entry, path string) error {
	switch {
	case e.Kind == gitproto.KindSymlink:
		return os.Symlink(e.LinkTarget, path)
	case e.Pointer != nil:
		b.lfsFiles = append(b.lfsFiles, lfsFile{path: path, oid: e.Pointer.OID, size: e.Pointer.Size, executable: e.Executable})
		return nil
	}
	r, err := e.Open()
	if err != nil {
		return err
	}
	return errors.Join(writeFile(path, r, modeOf(e.Executable)), r.Close())
}

func modeOf(executable bool) os.FileMode {
	if executable {
		return executableMode
	}
	return fileMode
}

// finish puts the LFS objects into the tree and moves it to its place. Every object must be in
// the store. After an error the build directory is gone.
func (b *treeBuild) finish() error {
	defer b.discard()
	for _, f := range b.lfsFiles {
		if err := b.link(f); err != nil {
			rel, _ := filepath.Rel(b.dir, f.path)
			return fmt.Errorf("store: tree entry %q: %w", filepath.ToSlash(rel), err)
		}
	}
	for dir := range b.dirs {
		// Set the mode outright: the one given to MkdirAll went through the process umask, and
		// pods read the tree as any user.
		if err := os.Chmod(dir, dirMode); err != nil {
			return fmt.Errorf("store: %w", err)
		}
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(b.final), dirMode); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if err := os.Rename(b.dir, b.final); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	return syncDir(filepath.Dir(b.final))
}

// link makes one LFS file of the tree: a hard link to the stored object.
func (b *treeBuild) link(f lfsFile) error {
	object := b.store.objectPath(f.oid)
	info, err := os.Lstat(object)
	if err != nil {
		return fmt.Errorf("LFS object %s is not in the store: %w", f.oid, err)
	}
	if !info.Mode().IsRegular() || info.Size() != f.size {
		return fmt.Errorf("LFS object %s is %d bytes in the store, its pointer says %d", f.oid, info.Size(), f.size)
	}
	if !f.executable {
		return os.Link(object, f.path)
	}
	// Hard links share one mode, and stored objects are not executable, so this file is a copy.
	r, err := os.Open(object)
	if err != nil {
		return err
	}
	return errors.Join(writeFile(f.path, r, executableMode), r.Close())
}

// discard removes the build directory. After finish has moved it away there is nothing to
// remove.
func (b *treeBuild) discard() {
	os.RemoveAll(b.dir)
}

// writeFile creates path with the content of r and exactly the given mode, and flushes it.
func writeFile(path string, r io.Reader, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	// The mode given to OpenFile went through the process umask.
	return errors.Join(err, f.Chmod(mode), f.Sync(), f.Close())
}
