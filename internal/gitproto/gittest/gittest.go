// Package gittest builds Git packs for tests, with go-git's encoder.
package gittest

import (
	"bytes"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"
)

// Mode is the kind of a tree entry.
type Mode int

// The kinds of entry a test tree can hold.
const (
	Regular Mode = iota
	Executable
	Symlink
)

// File is one entry of a commit's tree. Path may contain slashes; the directories are created.
// For a Symlink, Data is the target.
type File struct {
	Path string
	Data []byte
	Mode Mode
}

// Pack stores a commit whose tree holds files and returns the commit id and a pack with the
// commit, its trees and its blobs. window is the encoder's delta window; 0 turns deltas off.
func Pack(t testing.TB, files []File, window uint) (commit string, pack []byte) {
	t.Helper()
	b := &builder{t: t, store: memory.NewStorage()}
	root := b.tree(files)
	who := object.Signature{Name: "test", Email: "test@example.test", When: time.Unix(0, 0).UTC()}
	c := &object.Commit{Author: who, Committer: who, Message: "test\n", TreeHash: root}
	commitHash := b.put(c.Encode)

	var buf bytes.Buffer
	if _, err := packfile.NewEncoder(&buf, b.store, false).Encode(b.hashes, window); err != nil {
		t.Fatal(err)
	}
	return commitHash.String(), buf.Bytes()
}

type builder struct {
	t      testing.TB
	store  *memory.Storage
	hashes []plumbing.Hash
}

func (b *builder) put(encode func(plumbing.EncodedObject) error) plumbing.Hash {
	b.t.Helper()
	obj := b.store.NewEncodedObject()
	if err := encode(obj); err != nil {
		b.t.Fatal(err)
	}
	h, err := b.store.SetEncodedObject(obj)
	if err != nil {
		b.t.Fatal(err)
	}
	b.hashes = append(b.hashes, h)
	return h
}

func (b *builder) blob(data []byte) plumbing.Hash {
	return b.put(func(obj plumbing.EncodedObject) error {
		obj.SetType(plumbing.BlobObject)
		w, err := obj.Writer()
		if err != nil {
			return err
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
		return w.Close()
	})
}

// tree stores the tree for files, whose paths are relative to it, and returns its hash.
func (b *builder) tree(files []File) plumbing.Hash {
	tree := &object.Tree{}
	below := map[string][]File{}
	for _, f := range files {
		if dir, rest, nested := strings.Cut(f.Path, "/"); nested {
			below[dir] = append(below[dir], File{Path: rest, Data: f.Data, Mode: f.Mode})
			continue
		}
		mode := map[Mode]filemode.FileMode{Regular: filemode.Regular, Executable: filemode.Executable, Symlink: filemode.Symlink}[f.Mode]
		tree.Entries = append(tree.Entries, object.TreeEntry{Name: f.Path, Mode: mode, Hash: b.blob(f.Data)})
	}
	for dir, sub := range below {
		tree.Entries = append(tree.Entries, object.TreeEntry{Name: dir, Mode: filemode.Dir, Hash: b.tree(sub)})
	}
	sort.Sort(object.TreeEntrySorter(tree.Entries))
	return b.put(tree.Encode)
}
