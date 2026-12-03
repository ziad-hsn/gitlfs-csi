package gitproto

import (
	"bytes"
	"errors"
	"io"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing/format/packfile"

	"github.com/ziad-hsn/gitlfs-csi/internal/gitproto/gittest"
)

// buildPack returns a commit id and a pack for a flat tree of regular files. window is the
// encoder's delta window; 0 turns deltas off.
func buildPack(t *testing.T, files map[string][]byte, window uint) (string, []byte) {
	t.Helper()
	return buildPackWithLinks(t, files, nil, window)
}

// buildPackWithLinks is buildPack with symlinks: links maps a name to its target.
func buildPackWithLinks(t *testing.T, files map[string][]byte, links map[string]string, window uint) (string, []byte) {
	t.Helper()
	var entries []gittest.File
	for name, data := range files {
		entries = append(entries, gittest.File{Path: name, Data: data})
	}
	for name, target := range links {
		entries = append(entries, gittest.File{Path: name, Data: []byte(target), Mode: gittest.Symlink})
	}
	slices.SortFunc(entries, func(a, b gittest.File) int { return strings.Compare(a.Path, b.Path) })
	return gittest.Pack(t, entries, window)
}

// deltaEntries counts the delta entries of a pack.
func deltaEntries(t *testing.T, pack []byte) int {
	t.Helper()
	sc := packfile.NewScanner(bytes.NewReader(pack))
	_, count, err := sc.Header()
	if err != nil {
		t.Fatal(err)
	}
	deltas := 0
	for range count {
		oh, err := sc.NextObjectHeader()
		if err != nil {
			t.Fatal(err)
		}
		if oh.Type.IsDelta() {
			deltas++
		}
	}
	return deltas
}

const validPointer = "version https://git-lfs.github.com/spec/v1\n" +
	"oid sha256:4d7a214614ab2935c943f9e0ff69d22eadbb8f32b1258daaa5e2ca24d17e2393\n" +
	"size 12345\n"

func TestReadSnapshotOfBuiltPack(t *testing.T) {
	commit, pack := buildPack(t, map[string][]byte{
		"plain.txt": []byte("hello\n"),
		"model.bin": []byte(validPointer),
	}, 0)
	snap, err := ReadSnapshot(bytes.NewReader(pack), commit, SnapshotLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if snap.Commit != commit || len(snap.Entries) != 2 {
		t.Fatalf("commit %s, %d entries", snap.Commit, len(snap.Entries))
	}
	model, plain := snap.Entries[0], snap.Entries[1]
	if model.Path != "model.bin" || model.Pointer == nil || model.Pointer.Size != 12345 {
		t.Fatalf("model.bin: %+v", model)
	}
	if plain.Path != "plain.txt" || plain.Pointer != nil || plain.Size != 6 {
		t.Fatalf("plain.txt: %+v", plain)
	}
	r, err := plain.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if b, err := io.ReadAll(r); err != nil || string(b) != "hello\n" {
		t.Fatalf("plain.txt content %q, %v", b, err)
	}
}

func TestReadSnapshotOfANestedTree(t *testing.T) {
	commit, pack := gittest.Pack(t, []gittest.File{
		{Path: "models/a/weights.bin", Data: []byte(validPointer)},
		{Path: "models/a/config.json", Data: []byte("{}\n")},
		{Path: "bin/run", Data: []byte("#!/bin/sh\n"), Mode: gittest.Executable},
		{Path: "latest", Data: []byte("models/a"), Mode: gittest.Symlink},
	}, 0)
	snap, err := ReadSnapshot(bytes.NewReader(pack), commit, SnapshotLimits{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range snap.Entries {
		kind := "file"
		switch {
		case e.Kind == KindSymlink:
			kind = "link to " + e.LinkTarget
		case e.Pointer != nil:
			kind = "pointer"
		case e.Executable:
			kind = "executable"
		}
		got = append(got, e.Path+": "+kind)
	}
	want := []string{"bin/run: executable", "latest: link to models/a", "models/a/config.json: file", "models/a/weights.bin: pointer"}
	if !slices.Equal(got, want) {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestSnapshotPlainFile(t *testing.T) {
	const config = "[lfs]\n\turl = https://lfs.example.test/models\n"
	commit, pack := buildPackWithLinks(t, map[string][]byte{
		".lfsconfig": []byte(config),
		"empty":      {},
		"model.bin":  []byte(validPointer),
	}, map[string]string{"link": ".lfsconfig"}, 0)
	snap, err := ReadSnapshot(bytes.NewReader(pack), commit, SnapshotLimits{})
	if err != nil {
		t.Fatal(err)
	}

	data, ok, err := snap.PlainFile(".lfsconfig", 1024)
	if err != nil || !ok || string(data) != config {
		t.Fatalf(".lfsconfig: %q, %v, %v", data, ok, err)
	}
	if data, ok, err := snap.PlainFile("empty", 1024); err != nil || !ok || len(data) != 0 {
		t.Fatalf("empty: %q, %v, %v", data, ok, err)
	}
	for _, missing := range []string{"absent", ".lfsconfi", ".lfsconfig2", ""} {
		if _, ok, err := snap.PlainFile(missing, 1024); ok || err != nil {
			t.Errorf("%q: ok=%v, %v", missing, ok, err)
		}
	}
	if _, _, err := snap.PlainFile(".lfsconfig", int64(len(config))-1); !errors.Is(err, ErrLimit) {
		t.Errorf("over the limit: want ErrLimit, got %v", err)
	}
	if _, _, err := snap.PlainFile("model.bin", 1024); !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "LFS") {
		t.Errorf("LFS pointer: got %v", err)
	}
	if _, _, err := snap.PlainFile("link", 1024); !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("symlink: got %v", err)
	}
}

// A blob of zeros is a few kilobytes in the pack. The limit must reject it from the size in its
// header, without inflating it.
func TestInflatedLimitIsCheckedBeforeInflating(t *testing.T) {
	const blobSize = 64 << 20
	commit, pack := buildPack(t, map[string][]byte{"zeros": make([]byte, blobSize)}, 0)
	if len(pack) > 1<<20 {
		t.Fatalf("pack is %d bytes; the test needs a small pack", len(pack))
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := ReadSnapshot(bytes.NewReader(pack), commit, SnapshotLimits{MaxInflatedBytes: 1 << 20})
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("want ErrLimit, got %v", err)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > blobSize/4 {
		t.Fatalf("allocated %d bytes to reject a pack whose limit is 1 MiB", allocated)
	}
}

// A delta is small in the pack but produces a full object. The limit counts what it produces.
func TestInflatedLimitCountsDeltaTargets(t *testing.T) {
	const size = 64 << 10
	base := make([]byte, size)
	for i := range base {
		base[i] = byte(i*7 + i/251) // not compressible to nothing, and the same on every run
	}
	changed := bytes.Clone(base)
	copy(changed[size/2:], "changed")
	commit, pack := buildPack(t, map[string][]byte{"a": base, "b": changed}, 10)
	if deltaEntries(t, pack) == 0 {
		t.Fatal("the encoder produced no delta; the test needs one")
	}

	if _, err := ReadSnapshot(bytes.NewReader(pack), commit, SnapshotLimits{MaxInflatedBytes: size + size/2}); !errors.Is(err, ErrLimit) {
		t.Fatalf("limit below the two objects: want ErrLimit, got %v", err)
	}
	snap, err := ReadSnapshot(bytes.NewReader(pack), commit, SnapshotLimits{MaxInflatedBytes: 4 * size})
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range [][]byte{base, changed} {
		r, err := snap.Entries[i].Open()
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		r.Close()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s: content differs (%v)", snap.Entries[i].Path, err)
		}
	}
}

func TestReadSnapshotRejectsDamagedPacks(t *testing.T) {
	commit, pack := buildPack(t, map[string][]byte{"plain.txt": []byte(strings.Repeat("line\n", 200))}, 0)
	flipped := bytes.Clone(pack)
	flipped[len(flipped)/2] ^= 0xff
	tests := []struct {
		name string
		pack []byte
	}{
		{"data after the trailer", append(bytes.Clone(pack), "junk"...)},
		{"no trailer", pack[:len(pack)-20]},
		{"trailer cut", pack[:len(pack)-1]},
		{"cut in the middle", pack[:len(pack)/2]},
		{"header only", pack[:12]},
		{"empty", nil},
		{"flipped byte", flipped},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// One reader, so the whole input can arrive in a single read.
			if _, err := ReadSnapshot(bytes.NewReader(tt.pack), commit, SnapshotLimits{}); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	t.Run("pack size limit", func(t *testing.T) {
		_, err := ReadSnapshot(bytes.NewReader(pack), commit, SnapshotLimits{MaxPackBytes: int64(len(pack)) - 1})
		if !errors.Is(err, ErrLimit) {
			t.Fatalf("want ErrLimit, got %v", err)
		}
	})
	t.Run("pack exactly at the size limit", func(t *testing.T) {
		if _, err := ReadSnapshot(bytes.NewReader(pack), commit, SnapshotLimits{MaxPackBytes: int64(len(pack))}); err != nil {
			t.Fatal(err)
		}
	})
}
