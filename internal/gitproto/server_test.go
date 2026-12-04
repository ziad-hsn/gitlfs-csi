package gitproto

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

func TestDiscover(t *testing.T) {
	c := testClient(t)
	caps, err := c.Discover(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("object-format=%s commands=%v", caps.ObjectFormat, caps.Commands)
	if !caps.hasCommand("ls-refs") || !caps.hasCommand("fetch") {
		t.Fatalf("ls-refs and fetch must be advertised: %v", caps.Commands)
	}
	if !caps.hasFeature("fetch", "shallow") {
		t.Fatalf("fetch=shallow must be advertised: %v", caps.Commands["fetch"])
	}
	if caps.ObjectFormat != "sha1" {
		t.Fatalf("object format %q", caps.ObjectFormat)
	}
}

func TestDiscoverCredentials(t *testing.T) {
	t.Run("anonymous is refused with a challenge", func(t *testing.T) {
		c, err := NewClient(testURL(t), transport.Credentials{})
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Discover(testCtx(t))
		var he *transport.StatusError
		if !errors.As(err, &he) || he.StatusCode != http.StatusUnauthorized || he.Challenge == "" {
			t.Fatalf("want status 401 with a challenge, got %v", err)
		}
	})
	t.Run("wrong password is refused and not echoed", func(t *testing.T) {
		creds := testCreds(t)
		creds.Password = "definitely-not-the-password"
		c, err := NewClient(testURL(t), creds)
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Discover(testCtx(t))
		var he *transport.StatusError
		if !errors.As(err, &he) || he.StatusCode != http.StatusUnauthorized {
			t.Fatalf("want status 401, got %v", err)
		}
		if strings.Contains(err.Error(), creds.Password) {
			t.Fatal("error echoes the password")
		}
	})
	t.Run("missing repository", func(t *testing.T) {
		c, err := NewClient(testURL(t)[:strings.LastIndex(testURL(t), "/")]+"/no-such-repository.git", testCreds(t))
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Discover(testCtx(t))
		var he *transport.StatusError
		if !errors.As(err, &he) || (he.StatusCode != http.StatusNotFound && he.StatusCode != http.StatusUnauthorized && he.StatusCode != http.StatusForbidden) {
			t.Fatalf("want status 401, 403 or 404, got %v", err)
		}
	})
}

// The client sends credentials with its first request, so it does not follow a redirect: the
// target could be anywhere.
func TestRedirectIsRefused(t *testing.T) {
	c, err := NewClient(mustEnv(t, "LFSCSI_TEST_GIT_REDIRECT_URL"), testCreds(t))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Discover(testCtx(t))
	if err == nil || !strings.Contains(err.Error(), "redirects are not followed") {
		t.Fatalf("want a redirect refusal, got %v", err)
	}
}

func TestResponseTimeout(t *testing.T) {
	c := testClient(t)
	c.timeouts.Response = time.Microsecond
	_, err := c.Discover(testCtx(t))
	if !errors.Is(err, transport.ErrActivityTimeout) {
		t.Fatalf("want ErrActivityTimeout, got %v", err)
	}
}

// A body that stops arriving ends the request. The timeout here is shorter than the time the
// pack of the test commit takes to arrive, so the read fails before the pack is complete.
func TestActivityTimeoutCutsTheBody(t *testing.T) {
	fast := testClient(t)
	caps, err := fast.Discover(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	c := testClient(t)
	c.timeouts.Activity = time.Nanosecond
	pack, err := c.fetch(testCtx(t), caps, testCommit(t))
	if err == nil {
		_, err = io.Copy(io.Discard, pack)
		pack.Close()
	}
	if !errors.Is(err, transport.ErrActivityTimeout) {
		t.Fatalf("want ErrActivityTimeout, got %v", err)
	}
	if errors.Is(err, ErrProtocol) {
		t.Fatalf("a timeout must not be reported as a protocol violation: %v", err)
	}
}

func TestLsRefs(t *testing.T) {
	c := testClient(t)
	caps, err := c.Discover(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	refs, err := c.lsRefs(testCtx(t), caps, lsRefsOptions{Prefixes: []string{"refs/heads/"}, Peel: true, Symrefs: true})
	if err != nil {
		t.Fatal(err)
	}
	var main *ref
	for i := range refs {
		if refs[i].Name == "refs/heads/main" {
			main = &refs[i]
		}
	}
	if main == nil {
		t.Fatalf("refs/heads/main missing from %v", refs)
	}
	t.Logf("refs/heads/main -> %s (%d refs listed)", main.ID, len(refs))
	if !objectIDPattern.MatchString(main.ID) {
		t.Fatalf("bad id %q", main.ID)
	}
}

func TestFetchUnknownCommitFails(t *testing.T) {
	c := testClient(t)
	caps, err := c.Discover(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.fetch(testCtx(t), caps, strings.Repeat("ab", 20))
	if err == nil {
		t.Fatal("fetching a commit the repository does not have must fail")
	}
	t.Logf("server answer: %v", err)
	var re *RemoteError
	var he *transport.StatusError
	if !errors.As(err, &re) && !errors.As(err, &he) && !errors.Is(err, ErrProtocol) {
		t.Fatalf("unexpected error type %T: %v", err, err)
	}
}

func TestFetchRejectsBadCommitID(t *testing.T) {
	c := testClient(t)
	caps, err := c.Discover(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	commit := testCommit(t)
	for _, bad := range []string{"main", commit[:7], strings.ToUpper(commit), commit + "\n", ""} {
		if _, err := c.fetch(testCtx(t), caps, bad); err == nil {
			t.Errorf("Fetch(%q) must fail before any request", bad)
		}
	}
}

// manifestLine is one line of sha256sum output in text mode.
var manifestLine = regexp.MustCompile(`^([0-9a-f]{64})  (\S.*)$`)

// TestSnapshotMatchesManifest checks the fetched tree against the manifest stored in it, in both
// directions: every listed file is in the tree with the listed sha256, and every regular file in
// the manifest's directory is listed. For an LFS pointer the listed sha256 is the pointer's oid.
func TestSnapshotMatchesManifest(t *testing.T) {
	commit, manifest := testCommit(t), manifestPath(t)
	snap, err := ReadSnapshot(bytes.NewReader(fetchPack(t, commit)), commit, SnapshotLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if snap.Commit != commit {
		t.Fatalf("commit %s", snap.Commit)
	}
	byPath := map[string]*Entry{}
	for i := range snap.Entries {
		byPath[snap.Entries[i].Path] = &snap.Entries[i]
	}
	manifestEntry := byPath[manifest]
	if manifestEntry == nil {
		t.Fatalf("%s is missing from the tree", manifest)
	}
	if manifestEntry.Kind != KindFile || manifestEntry.Pointer != nil {
		t.Fatalf("%s must be a plain file, not a symlink or an LFS pointer", manifest)
	}
	rc, err := manifestEntry.Open()
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]string{}
	sc := bufio.NewScanner(rc)
	for sc.Scan() {
		m := manifestLine.FindStringSubmatch(sc.Text())
		if m == nil {
			t.Fatalf("malformed manifest line %q", sc.Text())
		}
		if _, dup := listed[m[2]]; dup {
			t.Fatalf("duplicate manifest entry %q", m[2])
		}
		listed[m[2]] = m[1]
	}
	rc.Close()
	if sc.Err() != nil {
		t.Fatal(sc.Err())
	}

	// Paths in the manifest are relative to its directory.
	dir := ""
	if d := path.Dir(manifest); d != "." {
		dir = d + "/"
	}
	pointers, plain := 0, 0
	for rel, sum := range listed {
		e := byPath[dir+rel]
		if e == nil {
			t.Errorf("%s is in the manifest but not in the tree", rel)
			continue
		}
		if e.Kind != KindFile {
			t.Errorf("%s is not a regular file", rel)
			continue
		}
		if e.Pointer != nil {
			pointers++
			if e.Pointer.OID != sum {
				t.Errorf("%s: pointer oid %s, manifest sha256 %s", rel, e.Pointer.OID, sum)
			}
			continue
		}
		plain++
		r, err := e.Open()
		if err != nil {
			t.Errorf("%s: %v", rel, err)
			continue
		}
		h := sha256.New()
		n, err := io.Copy(h, r)
		r.Close()
		if err != nil {
			t.Errorf("%s: %v", rel, err)
			continue
		}
		if n != e.Size {
			t.Errorf("%s: read %d bytes, blob size %d", rel, n, e.Size)
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != sum {
			t.Errorf("%s: sha256 %s, manifest %s", rel, got, sum)
		}
	}
	for p, e := range byPath {
		rel, ok := strings.CutPrefix(p, dir)
		if !ok || p == manifest || e.Kind != KindFile {
			continue
		}
		if _, ok := listed[rel]; !ok {
			t.Errorf("%s is in the tree but not in the manifest", p)
		}
	}
	if pointers == 0 || plain == 0 {
		t.Errorf("the manifest lists %d LFS pointers and %d plain files; the test repository needs both", pointers, plain)
	}
	t.Logf("%d entries in the tree; manifest: %d LFS pointers and %d plain files verified", len(snap.Entries), pointers, plain)
}

// TestFetchNonTipCommits checks that commits no branch or tag points at can be fetched.
func TestFetchNonTipCommits(t *testing.T) {
	c := testClient(t)
	caps, err := c.Discover(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	refs, err := c.lsRefs(testCtx(t), caps, lsRefsOptions{Prefixes: []string{"refs/heads/", "refs/tags/"}, Peel: true})
	if err != nil {
		t.Fatal(err)
	}
	tips := map[string]string{}
	for _, r := range refs {
		tips[r.ID] = r.Name
		if r.Peeled != "" {
			tips[r.Peeled] = r.Name
		}
	}
	for _, commit := range nonTipCommits(t) {
		t.Run(commit[:8], func(t *testing.T) {
			if name, ok := tips[commit]; ok {
				t.Fatalf("%s is the tip of %s; the test needs a commit no branch or tag points at", commit, name)
			}
			pack, err := c.fetch(testCtx(t), caps, commit)
			if err != nil {
				t.Fatal(err)
			}
			defer pack.Close()
			snap, err := ReadSnapshot(pack, commit, SnapshotLimits{})
			if err != nil {
				t.Fatal(err)
			}
			if len(snap.Entries) == 0 {
				t.Fatal("empty tree")
			}
			ptrs := 0
			for _, e := range snap.Entries {
				if e.Pointer != nil {
					ptrs++
				}
			}
			t.Logf("%s: %d entries, %d LFS pointers", commit[:8], len(snap.Entries), ptrs)
		})
	}
}

func TestFetchSnapshotEndToEnd(t *testing.T) {
	c := testClient(t)
	caps, err := c.Discover(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	commit := testCommit(t)
	snap, err := c.FetchSnapshot(testCtx(t), caps, commit, SnapshotLimits{})
	if err != nil {
		t.Fatal(err)
	}
	direct, err := ReadSnapshot(bytes.NewReader(fetchPack(t, commit)), commit, SnapshotLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Entries) == 0 || len(snap.Entries) != len(direct.Entries) {
		t.Fatalf("%d entries from FetchSnapshot, %d from the pack read directly", len(snap.Entries), len(direct.Entries))
	}
	for i, a := range snap.Entries {
		b := direct.Entries[i]
		samePointer := (a.Pointer == nil) == (b.Pointer == nil) && (a.Pointer == nil || *a.Pointer == *b.Pointer)
		if a.Path != b.Path || a.Kind != b.Kind || a.Executable != b.Executable || a.Size != b.Size || a.LinkTarget != b.LinkTarget || !samePointer {
			t.Fatalf("entry %d differs: %s (%d bytes) and %s (%d bytes)", i, a.Path, a.Size, b.Path, b.Size)
		}
	}
}

func TestReadSnapshotLimitsAndCorruption(t *testing.T) {
	commit := testCommit(t)
	pack := fetchPack(t, commit)
	t.Run("pack size limit", func(t *testing.T) {
		_, err := ReadSnapshot(bytes.NewReader(pack), commit, SnapshotLimits{MaxPackBytes: 1000})
		if !errors.Is(err, ErrLimit) {
			t.Fatalf("want ErrLimit, got %v", err)
		}
	})
	t.Run("inflated size limit", func(t *testing.T) {
		_, err := ReadSnapshot(bytes.NewReader(pack), commit, SnapshotLimits{MaxInflatedBytes: 1000})
		if !errors.Is(err, ErrLimit) {
			t.Fatalf("want ErrLimit, got %v", err)
		}
	})
	t.Run("entry limit", func(t *testing.T) {
		_, err := ReadSnapshot(bytes.NewReader(pack), commit, SnapshotLimits{MaxEntries: 5})
		if !errors.Is(err, ErrLimit) {
			t.Fatalf("want ErrLimit, got %v", err)
		}
	})
	t.Run("truncated pack", func(t *testing.T) {
		for _, cut := range []int{len(pack) / 2, len(pack) - 10, 8} {
			if _, err := ReadSnapshot(bytes.NewReader(pack[:cut]), commit, SnapshotLimits{}); err == nil {
				t.Errorf("pack cut at %d of %d bytes was accepted", cut, len(pack))
			}
		}
	})
	t.Run("flipped byte", func(t *testing.T) {
		bad := bytes.Clone(pack)
		bad[len(bad)/2] ^= 0xff
		if _, err := ReadSnapshot(bytes.NewReader(bad), commit, SnapshotLimits{}); err == nil {
			t.Error("corrupted pack was accepted")
		}
	})
	t.Run("trailing data", func(t *testing.T) {
		_, err := ReadSnapshot(io.MultiReader(bytes.NewReader(pack), strings.NewReader("junk")), commit, SnapshotLimits{})
		if err == nil {
			t.Error("data after the trailer was accepted")
		}
	})
	t.Run("wrong commit", func(t *testing.T) {
		_, err := ReadSnapshot(bytes.NewReader(pack), strings.Repeat("ab", 20), SnapshotLimits{})
		if err == nil || !strings.Contains(err.Error(), "not in the pack") {
			t.Fatalf("want a not-in-pack error, got %v", err)
		}
	})
	t.Run("bad commit id", func(t *testing.T) {
		if _, err := ReadSnapshot(bytes.NewReader(pack), "main", SnapshotLimits{}); err == nil {
			t.Error("non-hex commit accepted")
		}
	})
}
