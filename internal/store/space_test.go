package store

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/ziad-hsn/gitlfs-csi/internal/gitproto/gittest"
)

// pointerOfSize returns a pointer file that claims an object of the given size.
func pointerOfSize(oid string, size int64) []byte {
	return fmt.Appendf(nil, "version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, size)
}

func TestSpaceNeeded(t *testing.T) {
	const block = 4096
	s := openStore(t)
	stored := []byte("already in the store")
	storedPointer, _ := pointer(stored)
	putObject(t, s, stored)
	missing, half, tool := strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("d", 64)
	if err := os.WriteFile(s.Objects().PartialPath(half), make([]byte, 6000), 0o600); err != nil {
		t.Fatal(err)
	}
	snap := snapshot(t, []gittest.File{
		{Path: "stored.bin", Data: storedPointer},
		{Path: "missing.bin", Data: pointerOfSize(missing, 10000)},
		{Path: "missing-again.bin", Data: pointerOfSize(missing, 10000)},
		{Path: "half.bin", Data: pointerOfSize(half, 10000)},
		{Path: "tool", Data: pointerOfSize(tool, 5000), Mode: gittest.Executable},
		{Path: "plain.txt", Data: make([]byte, 100)},
		{Path: "empty.txt"},
		{Path: "link", Data: []byte("plain.txt"), Mode: gittest.Symlink},
	})
	want := int64(0) +
		3*block + // missing.bin: 10000 bytes, counted once
		1*block + // half.bin: 4000 of 10000 bytes still to come
		2*block + // tool: the object
		2*block + // tool: its executable copy in the tree
		1*block //   plain.txt
	if got := s.spaceNeeded(snap, block); got != want {
		t.Fatalf("got %d bytes, want %d", got, want)
	}
}

func TestCheckSpace(t *testing.T) {
	s := openStore(t)
	small := snapshot(t, []gittest.File{
		{Path: "plain.txt", Data: []byte("text\n")},
		{Path: "model.bin", Data: pointerOfSize(strings.Repeat("b", 64), 1<<20)},
	})
	if err := s.checkSpace(small); err != nil {
		t.Fatal(err)
	}
	// An exabyte does not fit anywhere.
	huge := snapshot(t, []gittest.File{{Path: "model.bin", Data: pointerOfSize(strings.Repeat("b", 64), 1<<60)}})
	err := s.checkSpace(huge)
	if !errors.Is(err, ErrNoSpace) || !strings.Contains(err.Error(), huge.Commit) || !strings.Contains(err.Error(), "needs 1152921504606846976 more bytes") {
		t.Fatalf("got %v", err)
	}
}
