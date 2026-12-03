// Package lfstest gives tests the LFS objects of the test repository and the way to its LFS
// server. A missing environment variable fails the test: the tests use real servers.
package lfstest

import (
	"context"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/gitproto"
	"github.com/ziad-hsn/gitlfs-csi/internal/lfs"
	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

func mustEnv(t testing.TB, key string) string {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		t.Fatalf("environment variable %s is required (tests use real servers)", key)
	}
	return v
}

// Credentials returns the credentials for the LFS server.
func Credentials(t testing.TB) transport.Credentials {
	t.Helper()
	return transport.Credentials{Username: mustEnv(t, "LFSCSI_TEST_LFS_USERNAME"), Password: mustEnv(t, "LFSCSI_TEST_LFS_PASSWORD")}
}

var (
	once        sync.Once
	snapshot    *gitproto.Snapshot
	errSnapshot error
)

// Snapshot returns the tree of the test commit. It is fetched once per test run.
func Snapshot(t testing.TB) *gitproto.Snapshot {
	t.Helper()
	gitURL, commit := mustEnv(t, "LFSCSI_TEST_GIT_URL"), mustEnv(t, "LFSCSI_TEST_COMMIT")
	creds := transport.Credentials{Username: mustEnv(t, "LFSCSI_TEST_GIT_USERNAME"), Password: mustEnv(t, "LFSCSI_TEST_GIT_PASSWORD")}
	once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		git, err := gitproto.NewClient(gitURL, creds)
		if err != nil {
			errSnapshot = err
			return
		}
		caps, err := git.Discover(ctx)
		if err != nil {
			errSnapshot = err
			return
		}
		snapshot, errSnapshot = git.FetchSnapshot(ctx, caps, commit, gitproto.SnapshotLimits{})
	})
	if errSnapshot != nil {
		t.Fatal(errSnapshot)
	}
	return snapshot
}

// Objects returns the LFS objects of the test commit, each once, smallest first. There are at
// least two.
func Objects(t testing.TB) []lfs.Object {
	t.Helper()
	seen := map[string]bool{}
	var objects []lfs.Object
	for _, e := range Snapshot(t).Entries {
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

// Endpoint returns the LFS endpoint of the test repository, found the way the driver finds it:
// from the repository's own configuration.
func Endpoint(t testing.TB) string {
	t.Helper()
	config, found, err := Snapshot(t).PlainFile(lfs.ConfigFile, lfs.MaxConfigFileSize)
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
