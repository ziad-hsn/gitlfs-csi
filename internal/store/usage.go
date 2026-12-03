package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Usage is what a store holds.
type Usage struct {
	// Objects is the number of LFS objects and ObjectBytes the sum of their sizes.
	Objects     int
	ObjectBytes int64
	// Trees is the number of complete trees.
	Trees int
	// Volumes is the number of volumes that have a reference.
	Volumes int
}

// Usage counts what the store holds. It reads the store's directories, one entry per object, so
// it is meant for an occasional reading, not for a loop.
func (s *Store) Usage() (Usage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var u Usage

	prefixes, err := os.ReadDir(filepath.Join(s.root, objectsDir))
	if err != nil {
		return Usage{}, fmt.Errorf("store: %w", err)
	}
	for _, prefix := range prefixes {
		objects, err := os.ReadDir(filepath.Join(s.root, objectsDir, prefix.Name()))
		if err != nil {
			return Usage{}, fmt.Errorf("store: %w", err)
		}
		for _, object := range objects {
			info, err := object.Info()
			if err != nil {
				return Usage{}, fmt.Errorf("store: %w", err)
			}
			u.Objects++
			u.ObjectBytes += info.Size()
		}
	}

	repositories, err := os.ReadDir(filepath.Join(s.root, treesDir))
	if err != nil {
		return Usage{}, fmt.Errorf("store: %w", err)
	}
	for _, repository := range repositories {
		trees, err := os.ReadDir(filepath.Join(s.root, treesDir, repository.Name()))
		if err != nil {
			return Usage{}, fmt.Errorf("store: %w", err)
		}
		u.Trees += len(trees)
	}

	references, err := os.ReadDir(filepath.Join(s.root, refsDir))
	if err != nil {
		return Usage{}, fmt.Errorf("store: %w", err)
	}
	for _, reference := range references {
		// A name ending in ".new" is a reference that was being written; it never took effect.
		if !strings.HasSuffix(reference.Name(), ".new") {
			u.Volumes++
		}
	}
	return u, nil
}
