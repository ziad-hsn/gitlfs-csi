package gitproto

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"sort"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/ziad-hsn/gitlfs-csi/internal/lfs"
	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// EntryKind distinguishes the two kinds of tree entry a snapshot contains. Directories are implied
// by paths; submodules are rejected.
type EntryKind int

const (
	// KindFile is a regular or executable file.
	KindFile EntryKind = iota
	// KindSymlink is a symbolic link whose target stays inside the tree.
	KindSymlink
)

// Entry is one file or symlink of a commit's tree.
type Entry struct {
	// Path is the slash-separated path from the repository root.
	Path string
	Kind EntryKind
	// Executable is the executable bit of a file.
	Executable bool
	// BlobID is the git object id of the blob (40 hex).
	BlobID string
	// Size is the size of the blob in bytes: the pointer file for an LFS pointer.
	Size int64
	// LinkTarget is the target of a symlink.
	LinkTarget string
	// Pointer is set when the blob is an LFS pointer file; the file's real content is the LFS
	// object it names.
	Pointer *lfs.Pointer

	obj plumbing.EncodedObject
}

// Open returns the blob contents (for an LFS pointer, the pointer file itself).
func (e *Entry) Open() (io.ReadCloser, error) { return e.obj.Reader() }

// Snapshot is the complete tree of one commit.
type Snapshot struct {
	// Commit is the commit id the tree belongs to.
	Commit string
	// TreeID is the id of the commit's root tree.
	TreeID string
	// Entries are sorted by Path.
	Entries []Entry
}

// PlainFile returns the contents of the file at path, and false when the tree has no entry there.
// The file must be a regular file stored in Git: a symlink or an LFS pointer is an error, and so
// is a file larger than limit bytes.
func (s *Snapshot) PlainFile(path string, limit int64) ([]byte, bool, error) {
	i := sort.Search(len(s.Entries), func(i int) bool { return s.Entries[i].Path >= path })
	if i == len(s.Entries) || s.Entries[i].Path != path {
		return nil, false, nil
	}
	e := &s.Entries[i]
	switch {
	case e.Kind != KindFile:
		return nil, true, fmt.Errorf("%w: %q is a symlink, not a file", ErrUnsupported, path)
	case e.Pointer != nil:
		return nil, true, fmt.Errorf("%w: %q is stored in LFS, not in Git", ErrUnsupported, path)
	case e.Size > limit:
		return nil, true, fmt.Errorf("%w: %q is %d bytes, more than %d", ErrLimit, path, e.Size, limit)
	}
	data, err := readAll(e.obj)
	if err != nil {
		return nil, true, fmt.Errorf("file %q: %w", path, err)
	}
	return data, true, nil
}

// SnapshotLimits bound the memory a snapshot may use. Zero fields take the defaults.
type SnapshotLimits struct {
	// MaxPackBytes bounds the pack, which is read into memory (default 512 MiB).
	MaxPackBytes int64
	// MaxInflatedBytes bounds what the pack inflates to: the size of every entry plus, for a
	// delta, the size of the object it produces (default 1 GiB). It is checked against the sizes
	// the pack declares, before the objects are loaded.
	MaxInflatedBytes int64
	// MaxEntries bounds the number of files and symlinks (default 1,000,000).
	MaxEntries int
}

func (l SnapshotLimits) withDefaults() SnapshotLimits {
	if l.MaxPackBytes == 0 {
		l.MaxPackBytes = 512 << 20
	}
	if l.MaxInflatedBytes == 0 {
		l.MaxInflatedBytes = 1 << 30
	}
	if l.MaxEntries == 0 {
		l.MaxEntries = 1_000_000
	}
	return l
}

const (
	maxTreeDepth   = 128
	maxPathBytes   = 4096
	maxSymlinkHops = 40
	maxLinkTarget  = 4096
)

// FetchSnapshot fetches the commit and builds its snapshot. It does not run discovery; caps comes
// from Discover.
func (c *Client) FetchSnapshot(ctx context.Context, caps *Capabilities, commit string, limits SnapshotLimits) (*Snapshot, error) {
	fr, err := c.Fetch(ctx, caps, commit)
	if err != nil {
		return nil, err
	}
	defer fr.Pack.Close()
	return ReadSnapshot(fr.Pack, commit, limits)
}

// ReadSnapshot reads a pack stream and returns the tree of commit, which must be in the pack.
// It holds the pack in memory, then its objects; limits bounds both.
func ReadSnapshot(pack io.Reader, commit string, limits SnapshotLimits) (*Snapshot, error) {
	limits = limits.withDefaults()
	if !objectIDPattern.MatchString(commit) {
		return nil, fmt.Errorf("%q is not a 40-hex commit id", commit)
	}
	data, err := readPack(pack, limits.MaxPackBytes)
	if err != nil {
		return nil, err
	}
	if err := checkPackSizes(data, limits.MaxInflatedBytes); err != nil {
		return nil, err
	}
	store := memory.NewStorage()
	parser, err := packfile.NewParserWithStorage(packfile.NewScanner(bytes.NewReader(data)), store)
	if err != nil {
		return nil, fmt.Errorf("pack: %w", err)
	}
	if _, err := parser.Parse(); err != nil {
		return nil, fmt.Errorf("pack: %w", err)
	}

	commitObj, err := object.GetCommit(store, plumbing.NewHash(commit))
	if err != nil {
		return nil, fmt.Errorf("commit %s is not in the pack: %w", commit, err)
	}
	tree, err := commitObj.Tree()
	if err != nil {
		return nil, fmt.Errorf("commit %s: root tree %s: %w", commit, commitObj.TreeHash, err)
	}
	snap := &Snapshot{Commit: commit, TreeID: commitObj.TreeHash.String()}
	w := &walker{store: store, limits: limits, snap: snap}
	if err := w.walk(tree, "", 0); err != nil {
		return nil, fmt.Errorf("commit %s: %w", commit, err)
	}
	sort.Slice(snap.Entries, func(i, j int) bool { return snap.Entries[i].Path < snap.Entries[j].Path })
	if err := checkSymlinks(snap.Entries); err != nil {
		return nil, fmt.Errorf("commit %s: %w", commit, err)
	}
	return snap, nil
}

type walker struct {
	store  *memory.Storage
	limits SnapshotLimits
	snap   *Snapshot
}

func (w *walker) walk(t *object.Tree, dir string, depth int) error {
	if depth > maxTreeDepth {
		return fmt.Errorf("%w: tree nested deeper than %d at %q", ErrLimit, maxTreeDepth, dir)
	}
	seen := make(map[string]struct{}, len(t.Entries))
	for _, te := range t.Entries {
		if err := validName(te.Name); err != nil {
			return fmt.Errorf("tree %s: %w", dir, err)
		}
		if _, dup := seen[te.Name]; dup {
			return protocolErrorf("tree %q lists %q twice", dir, te.Name)
		}
		seen[te.Name] = struct{}{}
		p := te.Name
		if dir != "" {
			p = dir + "/" + te.Name
		}
		if len(p) > maxPathBytes {
			return fmt.Errorf("%w: path longer than %d bytes under %q", ErrLimit, maxPathBytes, dir)
		}
		switch te.Mode {
		case filemode.Dir:
			sub, err := object.GetTree(w.store, te.Hash)
			if err != nil {
				return fmt.Errorf("directory %q (tree %s): %w", p, te.Hash, err)
			}
			if err := w.walk(sub, p, depth+1); err != nil {
				return err
			}
		case filemode.Regular, filemode.Executable, filemode.Symlink:
			if len(w.snap.Entries) >= w.limits.MaxEntries {
				return fmt.Errorf("%w: more than %d entries", ErrLimit, w.limits.MaxEntries)
			}
			e, err := w.entry(p, te)
			if err != nil {
				return err
			}
			w.snap.Entries = append(w.snap.Entries, e)
		case filemode.Submodule:
			return fmt.Errorf("%w: %q is a submodule (gitlink to %s); submodules are not supported", ErrUnsupported, p, te.Hash)
		default:
			return fmt.Errorf("%w: %q has file mode %06o", ErrUnsupported, p, uint32(te.Mode))
		}
	}
	return nil
}

func (w *walker) entry(p string, te object.TreeEntry) (Entry, error) {
	obj, err := w.store.EncodedObject(plumbing.BlobObject, te.Hash)
	if err != nil {
		return Entry{}, fmt.Errorf("file %q (blob %s): %w", p, te.Hash, err)
	}
	e := Entry{Path: p, BlobID: te.Hash.String(), Size: obj.Size(), obj: obj, Executable: te.Mode == filemode.Executable}
	if te.Mode == filemode.Symlink {
		if obj.Size() == 0 || obj.Size() > maxLinkTarget {
			return Entry{}, fmt.Errorf("symlink %q: target size %d is outside 1..%d", p, obj.Size(), maxLinkTarget)
		}
		data, err := readAll(obj)
		if err != nil {
			return Entry{}, fmt.Errorf("symlink %q: %w", p, err)
		}
		if bytes.IndexByte(data, 0) >= 0 {
			return Entry{}, fmt.Errorf("symlink %q: target contains NUL", p)
		}
		e.Kind, e.LinkTarget = KindSymlink, string(data)
		return e, nil
	}
	if obj.Size() < lfs.MaxPointerSize {
		data, err := readAll(obj)
		if err != nil {
			return Entry{}, fmt.Errorf("file %q: %w", p, err)
		}
		if lfs.LooksLikePointer(data) {
			ptr, err := lfs.ParsePointer(data)
			if err != nil {
				return Entry{}, fmt.Errorf("file %q (blob %s): %w", p, te.Hash, err)
			}
			e.Pointer = ptr
		}
	}
	return e, nil
}

func readAll(obj plumbing.EncodedObject) ([]byte, error) {
	r, err := obj.Reader()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func validName(n string) error {
	switch {
	case n == "" || n == "." || n == "..":
		return protocolErrorf("invalid tree entry name %q", n)
	case strings.ContainsAny(n, "/\x00"):
		return protocolErrorf("tree entry name %q contains a separator or NUL", transport.Printable([]byte(n), 40))
	case strings.EqualFold(n, ".git"):
		return fmt.Errorf("%w: tree entry named %q", ErrUnsupported, n)
	}
	return nil
}

// checkSymlinks verifies that no symlink, followed through any chain of other symlinks, leaves the
// tree. The resolution is physical: ".." after a symlinked component steps up from the link's
// target, not from the link's own directory.
func checkSymlinks(entries []Entry) error {
	links := map[string]string{}
	for _, e := range entries {
		if e.Kind == KindSymlink {
			links[e.Path] = e.LinkTarget
		}
	}
	for p, target := range links {
		if err := resolveWithin(links, p, target); err != nil {
			return err
		}
	}
	return nil
}

func resolveWithin(links map[string]string, linkPath, target string) error {
	if strings.HasPrefix(target, "/") {
		return fmt.Errorf("%w: symlink %q has absolute target %q", ErrUnsupported, linkPath, target)
	}
	var cur []string
	if d := path.Dir(linkPath); d != "." {
		cur = strings.Split(d, "/")
	}
	remaining := strings.Split(target, "/")
	hops := 0
	for len(remaining) > 0 {
		comp := remaining[0]
		remaining = remaining[1:]
		switch comp {
		case "", ".":
			continue
		case "..":
			if len(cur) == 0 {
				return fmt.Errorf("%w: symlink %q with target %q escapes the tree", ErrUnsupported, linkPath, target)
			}
			cur = cur[:len(cur)-1]
			continue
		}
		cur = append(cur, comp)
		if next, ok := links[strings.Join(cur, "/")]; ok {
			if hops++; hops > maxSymlinkHops {
				return fmt.Errorf("%w: symlink %q with target %q: more than %d symlink hops", ErrUnsupported, linkPath, target, maxSymlinkHops)
			}
			if strings.HasPrefix(next, "/") {
				return fmt.Errorf("%w: symlink %q reaches %q, which has absolute target %q", ErrUnsupported, linkPath, strings.Join(cur, "/"), next)
			}
			cur = cur[:len(cur)-1]
			remaining = append(strings.Split(next, "/"), remaining...)
		}
	}
	return nil
}

// limitReader fails with ErrLimit, rather than ending silently, when the stream is too long.
type limitReader struct {
	r     io.Reader
	left  int64
	limit int64
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.left <= 0 {
		// Probe for one more byte: exactly at the limit is fine, beyond it is not.
		var b [1]byte
		n, err := l.r.Read(b[:])
		if n > 0 {
			return 0, fmt.Errorf("%w: pack stream exceeds %d bytes", ErrLimit, l.limit)
		}
		return 0, err
	}
	if int64(len(p)) > l.left {
		p = p[:l.left]
	}
	n, err := l.r.Read(p)
	l.left -= int64(n)
	return n, err
}

const (
	packHeaderSize  = 12
	packTrailerSize = sha1.Size
)

// readPack reads the whole stream, at most limit bytes, and checks the trailer: the SHA-1 of
// everything before it. The check fails for a stream that was cut short, has no trailer, or
// carries data after the trailer.
func readPack(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(&limitReader{r: r, left: limit, limit: limit})
	if err != nil {
		if errors.Is(err, ErrLimit) {
			return nil, err
		}
		return nil, fmt.Errorf("pack: %w", err)
	}
	if len(data) < packHeaderSize+packTrailerSize {
		return nil, protocolErrorf("pack: %d bytes is too short for a pack", len(data))
	}
	body, trailer := data[:len(data)-packTrailerSize], data[len(data)-packTrailerSize:]
	if sum := sha1.Sum(body); !bytes.Equal(sum[:], trailer) {
		return nil, protocolErrorf("pack: the trailer is not the SHA-1 of the data before it (cut short, altered, or followed by other data)")
	}
	return data, nil
}

// checkPackSizes walks the pack without keeping any object and returns ErrLimit when loading it
// would take more than limit bytes: the inflated size of every entry plus, for a delta, the size
// of the object it produces. go-git's parser inflates every entry into memory before it reports
// a size, so the sizes the pack declares are checked here first. The scanner refuses an entry
// that inflates past its declared size.
func checkPackSizes(pack []byte, limit int64) error {
	sc := packfile.NewScanner(bytes.NewReader(pack))
	_, count, err := sc.Header()
	if err != nil {
		return fmt.Errorf("pack: %w", err)
	}
	left := limit
	take := func(n int64) error {
		if n < 0 || n > left {
			return fmt.Errorf("%w: inflated objects exceed %d bytes", ErrLimit, limit)
		}
		left -= n
		return nil
	}
	for range count {
		oh, err := sc.NextObjectHeader()
		if err != nil {
			return fmt.Errorf("pack: %w", err)
		}
		if err := take(oh.Length); err != nil {
			return err
		}
		var head deltaHead
		n, _, err := sc.NextObject(&head)
		if err != nil {
			return fmt.Errorf("pack: %w", err)
		}
		if n != oh.Length {
			return protocolErrorf("pack: entry at offset %d inflates to %d bytes, its header says %d", oh.Offset, n, oh.Length)
		}
		if !oh.Type.IsDelta() {
			continue
		}
		target, err := head.targetSize()
		if err != nil {
			return protocolErrorf("pack: delta at offset %d: %v", oh.Offset, err)
		}
		if err := take(target); err != nil {
			return err
		}
	}
	return nil
}

// deltaHead keeps the first bytes written to it and drops the rest. A delta starts with two
// sizes, the base object's and the target's, each a little-endian base-128 number.
type deltaHead struct {
	buf [2 * binary.MaxVarintLen64]byte
	n   int
}

func (d *deltaHead) Write(p []byte) (int, error) {
	d.n += copy(d.buf[d.n:], p)
	return len(p), nil
}

// targetSize returns the size of the object the delta produces.
func (d *deltaHead) targetSize() (int64, error) {
	b := d.buf[:d.n]
	_, n := binary.Uvarint(b)
	if n <= 0 {
		return 0, errors.New("base size is cut short or overflows")
	}
	target, m := binary.Uvarint(b[n:])
	if m <= 0 || target > math.MaxInt64 {
		return 0, errors.New("target size is cut short or overflows")
	}
	return int64(target), nil
}
