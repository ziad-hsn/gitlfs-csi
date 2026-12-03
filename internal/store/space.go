package store

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/ziad-hsn/gitlfs-csi/internal/gitproto"
)

// ErrNoSpace is wrapped by the error for a tree that does not fit on the store's filesystem.
var ErrNoSpace = errors.New("not enough free space in the store")

// checkSpace fails with ErrNoSpace when fetching and building the tree of snap would need more
// than the filesystem has free. It runs before anything is downloaded.
func (s *Store) checkSpace(snap *gitproto.Snapshot) error {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(s.root, &fs); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	blockSize := int64(fs.Bsize) //nolint:unconvert // Bsize is int32 on some architectures
	free := int64(fs.Bavail) * blockSize
	if need := s.spaceNeeded(snap, blockSize); need > free {
		return fmt.Errorf("%w: the tree of commit %s needs %d more bytes, %d are free", ErrNoSpace, snap.Commit, need, free)
	}
	return nil
}

// spaceNeeded returns the bytes the tree of snap will add to the store: the LFS objects it lacks,
// less what their partial downloads already hold, and the files the tree build writes. Each file
// counts in whole blocks.
func (s *Store) spaceNeeded(snap *gitproto.Snapshot, blockSize int64) int64 {
	blocks := func(size int64) int64 { return (size + blockSize - 1) / blockSize * blockSize }
	objects := s.Objects()
	counted := map[string]struct{}{}
	var need int64
	for i := range snap.Entries {
		e := &snap.Entries[i]
		switch {
		case e.Kind == gitproto.KindSymlink:
		case e.Pointer == nil:
			need += blocks(e.Size)
		default:
			if e.Executable {
				// Written as a copy, see treeBuild.link.
				need += blocks(e.Pointer.Size)
			}
			oid := e.Pointer.OID
			if _, done := counted[oid]; done || objects.Has(oid) {
				continue
			}
			counted[oid] = struct{}{}
			missing := e.Pointer.Size
			if info, err := os.Lstat(objects.PartialPath(oid)); err == nil && info.Size() <= missing {
				missing -= info.Size()
			}
			need += blocks(missing)
		}
	}
	return need
}
