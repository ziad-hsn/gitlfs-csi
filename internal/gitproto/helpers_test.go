package gitproto

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// mustEnv returns a required environment variable. The tests talk to a real server; a missing
// variable is a failure, not a skip.
func mustEnv(t testing.TB, key string) string {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		t.Fatalf("environment variable %s is required (tests use a real git server)", key)
	}
	return v
}

func testURL(t testing.TB) string { return mustEnv(t, "LFSCSI_TEST_GIT_URL") }

func testCreds(t testing.TB) transport.Credentials {
	return transport.Credentials{Username: mustEnv(t, "LFSCSI_TEST_GIT_USERNAME"), Password: mustEnv(t, "LFSCSI_TEST_GIT_PASSWORD")}
}

// testCommit is a commit of the test repository whose tree holds the manifest.
func testCommit(t testing.TB) string {
	t.Helper()
	const key = "LFSCSI_TEST_COMMIT"
	return mustCommitID(t, key, mustEnv(t, key))
}

// nonTipCommits are commits of the test repository that have a parent and that no branch or tag
// points at.
func nonTipCommits(t testing.TB) []string {
	t.Helper()
	const key = "LFSCSI_TEST_NON_TIP_COMMITS"
	ids := strings.Split(mustEnv(t, key), ",")
	for _, id := range ids {
		mustCommitID(t, key, id)
	}
	return ids
}

func mustCommitID(t testing.TB, key, id string) string {
	t.Helper()
	if !objectIDPattern.MatchString(id) {
		t.Fatalf("%s: %q is not a 40-hex commit id", key, id)
	}
	return id
}

// manifestPath is the path, in the tree of testCommit, of a file in sha256sum format that lists
// every other regular file in its directory.
func manifestPath(t testing.TB) string { return mustEnv(t, "LFSCSI_TEST_MANIFEST") }

func testClient(t testing.TB, opts ...Option) *Client {
	t.Helper()
	c, err := NewClient(testURL(t), testCreds(t), opts...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func testCtx(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

var (
	packMu    sync.Mutex
	packCache = map[string][]byte{}
)

// fetchPack returns the raw pack of a commit from the real server, fetched once per test run.
func fetchPack(t testing.TB, commit string) []byte {
	t.Helper()
	packMu.Lock()
	defer packMu.Unlock()
	if b, ok := packCache[commit]; ok {
		return b
	}
	c := testClient(t)
	caps, err := c.Discover(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	fr, err := c.Fetch(testCtx(t), caps, commit)
	if err != nil {
		t.Fatalf("fetch %s: %v", commit, err)
	}
	defer fr.Pack.Close()
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, fr.Pack); err != nil {
		t.Fatalf("reading pack of %s: %v", commit, err)
	}
	packCache[commit] = buf.Bytes()
	return buf.Bytes()
}
