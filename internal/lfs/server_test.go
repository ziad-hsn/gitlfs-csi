package lfs_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/gitproto"
	"github.com/ziad-hsn/gitlfs-csi/internal/lfs"
	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// The tests in this file talk to a real Git server and a real LFS server. A missing variable is
// a failure, not a skip.
func mustEnv(t testing.TB, key string) string {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		t.Fatalf("environment variable %s is required (tests use real servers)", key)
	}
	return v
}

func lfsCreds(t testing.TB) transport.Credentials {
	return transport.Credentials{Username: mustEnv(t, "LFSCSI_TEST_LFS_USERNAME"), Password: mustEnv(t, "LFSCSI_TEST_LFS_PASSWORD")}
}

func testCtx(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

var (
	snapshotOnce sync.Once
	snapshot     *gitproto.Snapshot
	errSnapshot  error
)

// testSnapshot fetches the tree of the test commit once per test run.
func testSnapshot(t testing.TB) *gitproto.Snapshot {
	t.Helper()
	snapshotOnce.Do(func() {
		git, err := gitproto.NewClient(mustEnv(t, "LFSCSI_TEST_GIT_URL"), transport.Credentials{
			Username: mustEnv(t, "LFSCSI_TEST_GIT_USERNAME"), Password: mustEnv(t, "LFSCSI_TEST_GIT_PASSWORD"),
		})
		if err != nil {
			errSnapshot = err
			return
		}
		caps, err := git.Discover(testCtx(t))
		if err != nil {
			errSnapshot = err
			return
		}
		snapshot, errSnapshot = git.FetchSnapshot(testCtx(t), caps, mustEnv(t, "LFSCSI_TEST_COMMIT"), gitproto.SnapshotLimits{})
	})
	if errSnapshot != nil {
		t.Fatal(errSnapshot)
	}
	return snapshot
}

// testObjects returns the LFS objects of the test commit, each once, smallest first.
func testObjects(t testing.TB) []lfs.Object {
	t.Helper()
	seen := map[string]bool{}
	var objects []lfs.Object
	for _, e := range testSnapshot(t).Entries {
		if e.Pointer != nil && !seen[e.Pointer.OID] {
			seen[e.Pointer.OID] = true
			objects = append(objects, lfs.Object{OID: e.Pointer.OID, Size: e.Pointer.Size})
		}
	}
	if len(objects) < 2 {
		t.Fatalf("the test commit has %d LFS objects; the tests need at least 2", len(objects))
	}
	slices.SortFunc(objects, func(a, b lfs.Object) int { return int(a.Size - b.Size) })
	return objects
}

// testEndpoint resolves the LFS endpoint the way the driver does: from the repository.
func testEndpoint(t testing.TB) string {
	t.Helper()
	config, found, err := testSnapshot(t).PlainFile(lfs.ConfigFile, lfs.MaxConfigFileSize)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		config = nil
	}
	endpoint, err := lfs.ResolveEndpoint("", config, mustEnv(t, "LFSCSI_TEST_GIT_URL"))
	if err != nil {
		t.Fatal(err)
	}
	return endpoint
}

func testClient(t testing.TB, opts ...lfs.Option) *lfs.Client {
	t.Helper()
	c, err := lfs.NewClient(testEndpoint(t), lfsCreds(t), opts...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// seen records the requests a client sends. Every request goes on to the real transport
// unchanged.
type seen struct {
	mu       sync.Mutex
	requests []request
}

type request struct {
	method, rng string
	status      int
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func (s *seen) wrap(next http.RoundTripper) http.RoundTripper {
	return roundTripper(func(req *http.Request) (*http.Response, error) {
		resp, err := next.RoundTrip(req)
		r := request{method: req.Method, rng: req.Header.Get("Range")}
		if resp != nil {
			r.status = resp.StatusCode
		}
		s.mu.Lock()
		s.requests = append(s.requests, r)
		s.mu.Unlock()
		return resp, err
	})
}

func (s *seen) count(match func(request) bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.requests {
		if match(r) {
			n++
		}
	}
	return n
}

// watch starts recording the requests of c.
func watch(c *lfs.Client) *seen {
	s := &seen{}
	c.WrapTransports(s.wrap)
	return s
}

func isBatch(r request) bool  { return r.method == http.MethodPost }
func isObject(r request) bool { return r.method == http.MethodGet }

// dirSink keeps partial files and finished objects in one directory.
type dirSink struct{ dir string }

// Each test has its own directory, so there is nobody to keep out.
func (s dirSink) Lock(context.Context, string) (func(), error) { return func() {}, nil }

func (s dirSink) Has(oid string) bool {
	_, err := os.Stat(filepath.Join(s.dir, oid))
	return err == nil
}

func (s dirSink) PartialPath(oid string) string { return filepath.Join(s.dir, oid+".partial") }
func (s dirSink) Complete(oid string) error {
	return os.Rename(s.PartialPath(oid), filepath.Join(s.dir, oid))
}

func fileSHA256(t testing.TB, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestEndpointComesFromTheRepository(t *testing.T) {
	want, err := transport.BaseURL(mustEnv(t, "LFSCSI_TEST_LFS_URL"))
	if err != nil {
		t.Fatal(err)
	}
	if got := testEndpoint(t); got != want {
		t.Fatal("the endpoint resolved from the repository is not LFSCSI_TEST_LFS_URL")
	}
}

func TestBatch(t *testing.T) {
	objects := testObjects(t)
	c := testClient(t, lfs.WithBatchSize(10))
	requests := watch(c)
	actions, err := c.Batch(testCtx(t), objects)
	if err != nil {
		t.Fatal(err)
	}
	if len(actions) != len(objects) {
		t.Fatalf("%d actions for %d objects", len(actions), len(objects))
	}
	expiring, total := 0, int64(0)
	for i, a := range actions {
		if a.Object != objects[i] || a.Href == "" {
			t.Fatalf("action %d does not belong to object %d", i, i)
		}
		if !a.Expires.IsZero() {
			expiring++
		}
		total += a.Size
	}
	if want := (len(objects) + 9) / 10; requests.count(isBatch) != want {
		t.Fatalf("%d batch requests, want %d", requests.count(isBatch), want)
	}
	t.Logf("%d objects, %d bytes in all, %d with an expiry, smallest %d bytes, largest %d bytes", len(objects), total, expiring, objects[0].Size, objects[len(objects)-1].Size)
}

func TestBatchCredentials(t *testing.T) {
	objects := testObjects(t)[:1]
	t.Run("anonymous is refused with a challenge", func(t *testing.T) {
		c, err := lfs.NewClient(testEndpoint(t), transport.Credentials{})
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Batch(testCtx(t), objects)
		var se *transport.StatusError
		if !errors.As(err, &se) || se.StatusCode != http.StatusUnauthorized || se.Challenge == "" {
			t.Fatalf("want status 401 with a challenge, got %v", err)
		}
	})
	t.Run("wrong password is refused and not echoed", func(t *testing.T) {
		creds := lfsCreds(t)
		creds.Password = "definitely-not-the-password"
		c, err := lfs.NewClient(testEndpoint(t), creds)
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Batch(testCtx(t), objects)
		var se *transport.StatusError
		if !errors.As(err, &se) || se.StatusCode != http.StatusUnauthorized {
			t.Fatalf("want status 401, got %v", err)
		}
		if strings.Contains(err.Error(), creds.Password) {
			t.Fatal("error echoes the password")
		}
	})
}

// An object the server does not have fails either in the batch answer or on the download.
func TestUnknownObject(t *testing.T) {
	unknown := lfs.Object{OID: strings.Repeat("ab", 32), Size: 1024}
	c := testClient(t, lfs.WithAttempts(2))
	err := c.Fetch(testCtx(t), []lfs.Object{unknown}, dirSink{t.TempDir()})
	var oe *lfs.ObjectError
	var se *transport.StatusError
	switch {
	case errors.As(err, &oe):
		t.Logf("refused in the batch answer: code %d", oe.Code)
	case errors.As(err, &se):
		t.Logf("refused on the download: status %d", se.StatusCode)
	default:
		t.Fatalf("want an ObjectError or a StatusError, got %v", err)
	}
	if !strings.Contains(err.Error(), unknown.OID) {
		t.Fatalf("the error does not name the object: %v", err)
	}
}

func TestFetch(t *testing.T) {
	objects := testObjects(t)[:2]
	sink := dirSink{t.TempDir()}
	c := testClient(t, lfs.WithConcurrency(2))
	requests := watch(c)
	if err := c.Fetch(testCtx(t), objects, sink); err != nil {
		t.Fatal(err)
	}
	for _, o := range objects {
		final := filepath.Join(sink.dir, o.OID)
		info, err := os.Stat(final)
		if err != nil || info.Size() != o.Size {
			t.Fatalf("object %s: %v, %v", o.OID[:8], info, err)
		}
		if got := fileSHA256(t, final); got != o.OID {
			t.Fatalf("object %s has sha256 %s", o.OID[:8], got[:8])
		}
		if _, err := os.Stat(sink.PartialPath(o.OID)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("partial file of %s is still there: %v", o.OID[:8], err)
		}
	}
	if requests.count(isBatch) != 1 || requests.count(isObject) < 2 {
		t.Fatalf("%d batch requests and %d object requests", requests.count(isBatch), requests.count(isObject))
	}
}

// An object the sink already has is not downloaded again, but the server is still asked about it:
// its answer is what entitles this repository to the object.
func TestFetchAsksAboutObjectsItAlreadyHas(t *testing.T) {
	o := testObjects(t)[0]
	sink := dirSink{t.TempDir()}
	c := testClient(t)
	if err := c.Fetch(testCtx(t), []lfs.Object{o}, sink); err != nil {
		t.Fatal(err)
	}
	requests := watch(c)
	if err := c.Fetch(testCtx(t), []lfs.Object{o}, sink); err != nil {
		t.Fatal(err)
	}
	if requests.count(isBatch) != 1 || requests.count(isObject) != 0 {
		t.Fatalf("%d batch requests and %d object requests, want 1 and 0", requests.count(isBatch), requests.count(isObject))
	}

	// A file with the id of an object the server refuses does not make the fetch succeed.
	unknown := lfs.Object{OID: strings.Repeat("cd", 32), Size: 3}
	if err := os.WriteFile(filepath.Join(sink.dir, unknown.OID), []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := c.Fetch(testCtx(t), []lfs.Object{o, unknown}, sink)
	var oe *lfs.ObjectError
	if !errors.As(err, &oe) || oe.OID != unknown.OID {
		t.Fatalf("want the server's refusal of the unknown object, got %v", err)
	}
}

// cancelOnComplete is a dirSink that ends a context when the first object is complete.
type cancelOnComplete struct {
	dirSink
	cancel context.CancelFunc
}

func (s cancelOnComplete) Complete(oid string) error {
	defer s.cancel()
	return s.dirSink.Complete(oid)
}

// Once its context has ended a fetch sends nothing and creates nothing.
func TestFetchStopsWhenItsContextEnds(t *testing.T) {
	objects := testObjects(t)[:4]
	names := func(dir string) []string {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range entries {
			out = append(out, e.Name())
		}
		return out
	}

	t.Run("ended before the fetch", func(t *testing.T) {
		sink := dirSink{t.TempDir()}
		c := testClient(t)
		requests := watch(c)
		ctx, cancel := context.WithCancel(testCtx(t))
		cancel()
		if err := c.Fetch(ctx, objects, sink); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v", err)
		}
		if got := names(sink.dir); len(got) != 0 || requests.count(isBatch)+requests.count(isObject) != 0 {
			t.Fatalf("files %q, %d requests; want neither", got, requests.count(isBatch)+requests.count(isObject))
		}
	})
	t.Run("ended after the first object", func(t *testing.T) {
		ctx, cancel := context.WithCancel(testCtx(t))
		sink := cancelOnComplete{dirSink{t.TempDir()}, cancel}
		c := testClient(t, lfs.WithConcurrency(1))
		if err := c.Fetch(ctx, objects, sink); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v", err)
		}
		if got := names(sink.dir); len(got) != 1 || got[0] != objects[0].OID {
			t.Fatalf("%d files in the sink, want only the first object", len(got))
		}
	})
}

// A partial file is continued with a Range request, and the result is the whole object.
func TestFetchResumes(t *testing.T) {
	o := testObjects(t)[0]
	if o.Size < 2 {
		t.Fatalf("the smallest object has %d bytes; the test needs at least 2", o.Size)
	}
	sink := dirSink{t.TempDir()}
	c := testClient(t)
	if err := c.Fetch(testCtx(t), []lfs.Object{o}, sink); err != nil {
		t.Fatal(err)
	}
	// Cut the object in half and hand it back as a partial file.
	final := filepath.Join(sink.dir, o.OID)
	half := o.Size / 2
	if err := os.Truncate(final, half); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(final, sink.PartialPath(o.OID)); err != nil {
		t.Fatal(err)
	}

	requests := watch(c)
	if err := c.Fetch(testCtx(t), []lfs.Object{o}, sink); err != nil {
		t.Fatal(err)
	}
	if got := fileSHA256(t, final); got != o.OID {
		t.Fatalf("resumed object has sha256 %s", got[:8])
	}
	ranged := requests.count(func(r request) bool { return isObject(r) && r.rng != "" && r.status == http.StatusPartialContent })
	if ranged != 1 || requests.count(isObject) != 1 {
		t.Fatalf("want one Range request answered with 206, got %+v", requests.requests)
	}
}

// A partial file that is not a prefix of the object is found out by the hash and removed; the
// next fetch starts clean.
func TestFetchRejectsAWrongPartialFile(t *testing.T) {
	o := testObjects(t)[0]
	sink := dirSink{t.TempDir()}
	if err := os.WriteFile(sink.PartialPath(o.OID), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := testClient(t)
	err := c.Fetch(testCtx(t), []lfs.Object{o}, sink)
	if !errors.Is(err, lfs.ErrContentMismatch) || !strings.Contains(err.Error(), o.OID) {
		t.Fatalf("want a content mismatch naming the object, got %v", err)
	}
	if _, err := os.Stat(sink.PartialPath(o.OID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the wrong partial file is still there: %v", err)
	}
	if err := c.Fetch(testCtx(t), []lfs.Object{o}, sink); err != nil {
		t.Fatal(err)
	}
	if got := fileSHA256(t, filepath.Join(sink.dir, o.OID)); got != o.OID {
		t.Fatalf("object has sha256 %s", got[:8])
	}
}

// A partial file longer than the object cannot be a prefix of it and is replaced.
func TestFetchReplacesAPartialFileThatIsTooLong(t *testing.T) {
	o := testObjects(t)[0]
	sink := dirSink{t.TempDir()}
	if err := os.WriteFile(sink.PartialPath(o.OID), make([]byte, o.Size+10), 0o600); err != nil {
		t.Fatal(err)
	}
	c := testClient(t)
	requests := watch(c)
	if err := c.Fetch(testCtx(t), []lfs.Object{o}, sink); err != nil {
		t.Fatal(err)
	}
	if got := fileSHA256(t, filepath.Join(sink.dir, o.OID)); got != o.OID {
		t.Fatalf("object has sha256 %s", got[:8])
	}
	if requests.count(func(r request) bool { return isObject(r) && r.rng != "" }) != 0 {
		t.Fatalf("a Range request was sent: %+v", requests.requests)
	}
}

// TestFetchEveryObject downloads every LFS object of the test commit. The largest one is
// interrupted first and then resumed. The objects need room, so the test runs only when
// LFSCSI_TEST_ALL_OBJECTS_DIR names a directory to work in; it removes what it wrote.
func TestFetchEveryObject(t *testing.T) {
	parent := os.Getenv("LFSCSI_TEST_ALL_OBJECTS_DIR")
	if parent == "" {
		t.Skip("LFSCSI_TEST_ALL_OBJECTS_DIR is not set")
	}
	dir, err := os.MkdirTemp(parent, "objects-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sink := dirSink{dir}
	objects := testObjects(t)
	largest := objects[len(objects)-1]
	c := testClient(t, lfs.WithConcurrency(2))

	// Stop the first fetch once part of the largest object is on disk.
	cut := min(largest.Size/2, 64<<20)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for ctx.Err() == nil {
			if info, err := os.Stat(sink.PartialPath(largest.OID)); err == nil && info.Size() >= cut {
				cancel()
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	err = c.Fetch(ctx, []lfs.Object{largest}, sink)
	cancel()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want the interrupted fetch to end with context.Canceled, got %v", err)
	}
	info, err := os.Stat(sink.PartialPath(largest.OID))
	if err != nil || info.Size() < cut || info.Size() >= largest.Size {
		t.Fatalf("partial file after the interruption: %v, %v", info, err)
	}
	kept := info.Size()

	requests := watch(c)
	all, stop := context.WithTimeout(context.Background(), 2*time.Hour)
	defer stop()
	start := time.Now()
	if err := c.Fetch(all, objects, sink); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	resumed := requests.count(func(r request) bool { return isObject(r) && r.rng != "" && r.status == http.StatusPartialContent })
	if resumed != 1 || requests.count(isObject) != len(objects) {
		t.Fatalf("%d object requests, %d of them resumed; want %d and 1", requests.count(isObject), resumed, len(objects))
	}

	var total int64
	for _, o := range objects {
		if got := fileSHA256(t, filepath.Join(dir, o.OID)); got != o.OID {
			t.Errorf("object %s has sha256 %s", o.OID[:8], got[:8])
		}
		total += o.Size
	}
	t.Logf("%d objects, %d bytes, fetched in %s; the largest (%d bytes) resumed from byte %d", len(objects), total, elapsed.Round(time.Second), largest.Size, kept)
}

// With the clock moved past every expiry, each action is renewed before it is used.
func TestFetchRenewsAnExpiredAction(t *testing.T) {
	o := testObjects(t)[0]
	c := testClient(t)
	actions, err := c.Batch(testCtx(t), []lfs.Object{o})
	if err != nil {
		t.Fatal(err)
	}
	if actions[0].Expires.IsZero() {
		t.Skip("the server's actions do not expire")
	}
	c.SetClock(func() time.Time { return time.Now().Add(24 * time.Hour) })
	requests := watch(c)
	sink := dirSink{t.TempDir()}
	if err := c.Fetch(testCtx(t), []lfs.Object{o}, sink); err != nil {
		t.Fatal(err)
	}
	if got := fileSHA256(t, filepath.Join(sink.dir, o.OID)); got != o.OID {
		t.Fatalf("object has sha256 %s", got[:8])
	}
	// One batch request for the fetch, one more to renew the action it returned.
	if requests.count(isBatch) != 2 {
		t.Fatalf("%d batch requests, want 2: %+v", requests.count(isBatch), requests.requests)
	}
}
