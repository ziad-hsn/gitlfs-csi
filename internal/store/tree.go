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

// buildTree writes the tree of snap, with every LFS pointer replaced by its object, and moves it
// to its place in one rename, so a tree is either complete or absent. Every LFS object of the
// snapshot must already be in the store. Building a tree that exists is a no-op.
func (s *Store) buildTree(t Tree, snap *gitproto.Snapshot) error {
	final, err := s.TreePath(t)
	if err != nil {
		return err
	}
	if snap.Commit != t.Commit {
		return fmt.Errorf("store: snapshot is of commit %s, not %s", snap.Commit, t.Commit)
	}
	if _, err := os.Lstat(final); err == nil {
		return nil
	}
	build, err := os.MkdirTemp(filepath.Join(s.root, tmpTreesDir), t.Commit+"-")
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	// Nothing is left to remove once the rename below has happened.
	defer os.RemoveAll(build)

	dirs := map[string]struct{}{build: {}}
	for i := range snap.Entries {
		e := &snap.Entries[i]
		path := filepath.Join(build, filepath.FromSlash(e.Path))
		for dir := filepath.Dir(path); dir != build; dir = filepath.Dir(dir) {
			if _, known := dirs[dir]; known {
				break
			}
			dirs[dir] = struct{}{}
		}
		if err := os.MkdirAll(filepath.Dir(path), dirMode); err != nil {
			return fmt.Errorf("store: %w", err)
		}
		if err := s.writeEntry(e, path); err != nil {
			return fmt.Errorf("store: tree entry %q: %w", e.Path, err)
		}
	}
	for dir := range dirs {
		// Set the mode outright: the one given to MkdirAll went through the process umask, and
		// pods read the tree as any user.
		if err := os.Chmod(dir, dirMode); err != nil {
			return fmt.Errorf("store: %w", err)
		}
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(final), dirMode); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if err := os.Rename(build, final); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	return syncDir(filepath.Dir(final))
}

// writeEntry creates one file or symlink of a tree at path.
func (s *Store) writeEntry(e *gitproto.Entry, path string) error {
	mode := os.FileMode(fileMode)
	if e.Executable {
		mode = executableMode
	}
	switch {
	case e.Kind == gitproto.KindSymlink:
		return os.Symlink(e.LinkTarget, path)
	case e.Pointer == nil:
		r, err := e.Open()
		if err != nil {
			return err
		}
		return errors.Join(writeFile(path, r, mode), r.Close())
	}

	object := s.objectPath(e.Pointer.OID)
	info, err := os.Lstat(object)
	if err != nil {
		return fmt.Errorf("LFS object %s is not in the store: %w", e.Pointer.OID, err)
	}
	if !info.Mode().IsRegular() || info.Size() != e.Pointer.Size {
		return fmt.Errorf("LFS object %s is %d bytes in the store, its pointer says %d", e.Pointer.OID, info.Size(), e.Pointer.Size)
	}
	if !e.Executable {
		return os.Link(object, path)
	}
	// Hard links share one mode, and stored objects are not executable, so this file is a copy.
	r, err := os.Open(object)
	if err != nil {
		return err
	}
	return errors.Join(writeFile(path, r, mode), r.Close())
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
