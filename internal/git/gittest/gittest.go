// Package gittest gives the tests of other packages a git.Runner and the test repositories. A
// missing environment variable fails the test: the tests use real servers.
package gittest

import (
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/askpass"
	"github.com/ziad-hsn/gitlfs-csi/internal/git"
)

// Askpass makes the test binary the askpass program when git has started it as one, with a
// question as its only argument and the server's socket in the environment: it answers and
// exits. Otherwise it returns. Call it first in TestMain.
func Askpass() {
	if os.Getenv(askpass.EnvSocket) == "" || len(os.Args) != 2 {
		return
	}
	if err := askpass.Ask(os.Args[1], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// Main runs the tests of a package whose tests run git and need nothing else set up. It does
// not return.
func Main(m *testing.M) {
	Askpass()
	os.Exit(m.Run())
}

func mustEnv(t testing.TB, key string) string {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		t.Fatalf("environment variable %s is required (tests use real servers)", key)
	}
	return v
}

// Runner returns a git.Runner whose askpass program is the test binary; see Askpass. Zero for
// noProgress keeps git's default time.
func Runner(t testing.TB, noProgress time.Duration) *git.Runner {
	t.Helper()
	// A socket path has to be short.
	dir, err := os.MkdirTemp("", "ap")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	server, err := askpass.Listen(filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r, err := git.New(git.Options{Askpass: server, AskpassProgram: self, NoProgress: noProgress, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// Repository is one of the two test repositories: the same commits, in the SHA-1 and in the
// SHA-256 object format.
type Repository struct {
	Name, URL string
	// Tip is the commit the branch main points at; NonTip are older commits, the first without
	// files in LFS.
	Tip    string
	NonTip []string
}

// Repositories returns the test repositories.
func Repositories(t testing.TB) []Repository {
	t.Helper()
	return []Repository{
		{"sha1", mustEnv(t, "LFSCSI_TEST_GIT_URL"), mustEnv(t, "LFSCSI_TEST_COMMIT"), strings.Split(mustEnv(t, "LFSCSI_TEST_NON_TIP_COMMITS"), ",")},
		{"sha256", mustEnv(t, "LFSCSI_TEST_SHA256_GIT_URL"), mustEnv(t, "LFSCSI_TEST_SHA256_COMMIT"), strings.Split(mustEnv(t, "LFSCSI_TEST_SHA256_NON_TIP_COMMITS"), ",")},
	}
}

// Credentials returns the credential for the server of the test repositories.
func Credentials(t testing.TB) []askpass.Credential {
	t.Helper()
	u, err := url.Parse(mustEnv(t, "LFSCSI_TEST_GIT_URL"))
	if err != nil {
		t.Fatal(err)
	}
	return []askpass.Credential{{
		URL:      u.Scheme + "://" + u.Host,
		Username: mustEnv(t, "LFSCSI_TEST_GIT_USERNAME"),
		Password: mustEnv(t, "LFSCSI_TEST_GIT_PASSWORD"),
	}}
}

// SilentServer returns the URL of a server that accepts connections and never answers.
func SilentServer(t testing.TB) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { l.Close(); close(done) })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() { <-done; conn.Close() }()
		}
	}()
	return "http://" + l.Addr().String() + "/repo.git"
}
