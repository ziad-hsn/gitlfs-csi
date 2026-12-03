package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// AddReference records that a volume uses a tree. A tree with a reference is not collected, and
// neither is anything a fetch of it has downloaded so far, so the reference may be recorded
// before the tree exists. A volume has one reference; recording another replaces it.
func (s *Store) AddReference(volumeID string, tree Tree) error {
	if err := tree.validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path := s.refPath(volumeID)
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(tree.Repository+"/"+tree.Commit+"\n"), 0o600); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	return syncDir(filepath.Dir(path))
}

// RemoveReference drops the reference of a volume. A volume without one is not an error.
func (s *Store) RemoveReference(volumeID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	path := s.refPath(volumeID)
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("store: %w", err)
	}
	return syncDir(filepath.Dir(path))
}

// refPath returns the file that holds the reference of a volume. Volume ids are opaque, so the
// file is named by the id's SHA-256.
func (s *Store) refPath(volumeID string) string {
	return filepath.Join(s.root, refsDir, digest(volumeID))
}

// referenced returns the trees that have a reference. The caller holds s.mu.
func (s *Store) referenced() (map[Tree]struct{}, error) {
	dir := filepath.Join(s.root, refsDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	trees := map[Tree]struct{}{}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".new") {
			// A reference that was being written when the process stopped; it never took effect.
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("store: %w", err)
		}
		repository, commit, ok := strings.Cut(strings.TrimSuffix(string(data), "\n"), "/")
		tree := Tree{Repository: repository, Commit: commit}
		if !ok || tree.validate() != nil {
			return nil, fmt.Errorf("store: reference file %s does not name a tree", entry.Name())
		}
		trees[tree] = struct{}{}
	}
	return trees, nil
}

// Collect removes what nothing uses any more:
//
//   - a tree without a reference;
//   - while no fetch is running, what is left in tmp/trees;
//   - while no fetch is running and every referenced tree exists, the objects no tree links to
//     and the partial downloads.
//
// The last rule keeps what a fetch has downloaded when the fetch stops before its tree is built:
// the volume still has its reference, and the next fetch continues from there.
func (s *Store) Collect() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	referenced, err := s.referenced()
	if err != nil {
		return err
	}
	if err := s.collectTrees(referenced); err != nil {
		return err
	}
	for _, j := range s.jobs {
		select {
		case <-j.done:
		default:
			// A fetch is running. Its downloads and its build directory look unused.
			return nil
		}
	}
	if err := removeChildren(filepath.Join(s.root, tmpTreesDir)); err != nil {
		return err
	}
	for tree := range referenced {
		path, err := s.TreePath(tree)
		if err != nil {
			return err
		}
		if _, err := os.Lstat(path); err != nil {
			// This tree is still to be fetched; keep what was downloaded for it.
			return nil
		}
	}
	if err := removeChildren(filepath.Join(s.root, tmpObjectsDir)); err != nil {
		return err
	}
	return s.collectObjects()
}

// collectTrees removes the trees that are not in referenced. A tree is first renamed out of
// trees/, so that one that is only partly removed is never taken for a complete tree.
func (s *Store) collectTrees(referenced map[Tree]struct{}) error {
	root := filepath.Join(s.root, treesDir)
	repositories, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	for _, repository := range repositories {
		dir := filepath.Join(root, repository.Name())
		commits, err := os.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("store: %w", err)
		}
		left := len(commits)
		for _, commit := range commits {
			if _, ok := referenced[Tree{Repository: repository.Name(), Commit: commit.Name()}]; ok {
				continue
			}
			doomed, err := os.MkdirTemp(filepath.Join(s.root, tmpTreesDir), "removed-")
			if err != nil {
				return fmt.Errorf("store: %w", err)
			}
			if err := os.Rename(filepath.Join(dir, commit.Name()), filepath.Join(doomed, commit.Name())); err != nil {
				return fmt.Errorf("store: %w", err)
			}
			if err := os.RemoveAll(doomed); err != nil {
				return fmt.Errorf("store: %w", err)
			}
			left--
		}
		if left == 0 {
			if err := os.Remove(dir); err != nil {
				return fmt.Errorf("store: %w", err)
			}
		}
	}
	return syncDir(root)
}

// collectObjects removes the objects that no tree links to: those whose link count is 1.
func (s *Store) collectObjects() error {
	root := filepath.Join(s.root, objectsDir)
	prefixes, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	for _, prefix := range prefixes {
		dir := filepath.Join(root, prefix.Name())
		objects, err := os.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("store: %w", err)
		}
		for _, object := range objects {
			info, err := object.Info()
			if err != nil {
				return fmt.Errorf("store: %w", err)
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				return fmt.Errorf("store: no link count for %s", object.Name())
			}
			if stat.Nlink > 1 {
				continue
			}
			if err := os.Remove(filepath.Join(dir, object.Name())); err != nil {
				return fmt.Errorf("store: %w", err)
			}
		}
	}
	return nil
}

// removeChildren empties a directory.
func removeChildren(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return fmt.Errorf("store: %w", err)
		}
	}
	return nil
}
