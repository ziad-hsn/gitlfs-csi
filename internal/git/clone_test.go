package git

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/askpass"
)

// TestMain makes the test binary the askpass program too: git starts it with a question as its
// only argument and the server's socket in the environment.
func TestMain(m *testing.M) {
	if ran, status := askpass.Program(os.Args, os.Stdout, os.Stderr); ran {
		os.Exit(status)
	}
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

// repository is one of the two test repositories.
type repository struct {
	name, url, tip string
	nonTip         []string
}

func repositories(t testing.TB) []repository {
	t.Helper()
	return []repository{
		{"sha1", mustEnv(t, "LFSCSI_TEST_GIT_URL"), mustEnv(t, "LFSCSI_TEST_COMMIT"), strings.Split(mustEnv(t, "LFSCSI_TEST_NON_TIP_COMMITS"), ",")},
		{"sha256", mustEnv(t, "LFSCSI_TEST_SHA256_GIT_URL"), mustEnv(t, "LFSCSI_TEST_SHA256_COMMIT"), strings.Split(mustEnv(t, "LFSCSI_TEST_SHA256_NON_TIP_COMMITS"), ",")},
	}
}

func serverOf(t testing.TB, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Scheme + "://" + u.Host
}

// credentials returns the credential for the test server.
func credentials(t testing.TB) []askpass.Credential {
	t.Helper()
	return []askpass.Credential{{
		URL:      serverOf(t, mustEnv(t, "LFSCSI_TEST_GIT_URL")),
		Username: mustEnv(t, "LFSCSI_TEST_GIT_USERNAME"),
		Password: mustEnv(t, "LFSCSI_TEST_GIT_PASSWORD"),
	}}
}

func testRunner(t testing.TB, noProgress time.Duration) *Runner {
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
	r, err := New(Options{Askpass: server, AskpassProgram: self, NoProgress: noProgress, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func testCtx(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// request returns a clone request with fresh directories.
func request(t testing.TB, repositoryURL string) Request {
	t.Helper()
	dir := t.TempDir()
	return Request{URL: repositoryURL, Tree: filepath.Join(dir, "tree"), Scratch: filepath.Join(dir, "scratch"), Credentials: credentials(t)}
}

// plainClone checks a commit out the way a user with git and git-lfs installed does, and
// returns the working tree.
func plainClone(t *testing.T, repositoryURL, commit string) string {
	t.Helper()
	u, err := url.Parse(repositoryURL)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(mustEnv(t, "LFSCSI_TEST_GIT_USERNAME"), mustEnv(t, "LFSCSI_TEST_GIT_PASSWORD"))
	dir := filepath.Join(t.TempDir(), "plain")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{
			"-c", "filter.lfs.clean=git-lfs clean -- %f", "-c", "filter.lfs.smudge=git-lfs smudge -- %f",
			"-c", "filter.lfs.process=git-lfs filter-process", "-c", "filter.lfs.required=true",
			"-c", "advice.detachedHead=false",
		}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", args[0], err, bytes.ReplaceAll(out, []byte(mustEnv(t, "LFSCSI_TEST_GIT_PASSWORD")), []byte("<password>")))
		}
	}
	git("clone", "--quiet", "--no-checkout", u.String(), dir)
	git("-C", dir, "checkout", "--quiet", commit)
	return dir
}

// listing describes every entry under dir, except git's own directory: kind, permission bits
// that git records, and content.
func listing(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if rel == ".git" {
			return fs.SkipDir
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			out = append(out, rel+"/")
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			out = append(out, rel+" -> "+target)
		default:
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			h := sha256.New()
			if _, err := io.Copy(h, f); err != nil {
				return err
			}
			out = append(out, fmt.Sprintf("%s executable=%t size=%d sha256=%x", rel, info.Mode()&0o100 != 0, info.Size(), h.Sum(nil)))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// A clone gives the files a plain git clone with git-lfs gives, for both object formats, for a
// commit that is a tip, for commits that are not, and for a branch.
func TestCloneMatchesAPlainClone(t *testing.T) {
	r := testRunner(t, 0)
	branch := mustEnv(t, "LFSCSI_TEST_BRANCH")
	for _, repo := range repositories(t) {
		cases := []struct {
			name, commit, branch, want string
		}{
			{"the tip by id", repo.tip, "", repo.tip},
			{"an older commit with LFS files", repo.nonTip[len(repo.nonTip)-1], "", repo.nonTip[len(repo.nonTip)-1]},
			{"an older commit without LFS files", repo.nonTip[0], "", repo.nonTip[0]},
			{"a branch", "", branch, repo.tip},
		}
		for _, tc := range cases {
			t.Run(repo.name+"/"+tc.name, func(t *testing.T) {
				req := request(t, repo.url)
				req.Commit, req.Branch = tc.commit, tc.branch
				commit, err := r.Clone(testCtx(t), req)
				if err != nil {
					t.Fatal(err)
				}
				if commit != tc.want {
					t.Fatalf("cloned commit %s, want %s", commit, tc.want)
				}
				got, want := listing(t, req.Tree), listing(t, plainClone(t, repo.url, tc.want))
				if !slices.Equal(got, want) {
					t.Fatalf("the tree differs from a plain clone:\n got %d entries: %q\nwant %d entries: %q", len(got), got, len(want), want)
				}
				if len(got) == 0 {
					t.Fatal("the tree is empty")
				}
				if _, err := os.Lstat(filepath.Join(req.Tree, ".git")); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("the tree contains .git: %v", err)
				}
				if _, err := os.Lstat(req.Scratch); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("git's own directory is still there: %v", err)
				}
			})
		}
	}
}

// absent fails the test when a failed clone left a directory behind.
func absent(t *testing.T, req Request) {
	t.Helper()
	for _, dir := range []string{req.Tree, req.Scratch} {
		if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s is left after a failed clone: %v", dir, err)
		}
	}
}

// A value that git could read as an option never reaches git.
func TestCloneRefusesValuesGitCouldReadAsOptions(t *testing.T) {
	r := testRunner(t, 0)
	good := repositories(t)[0]
	for _, tc := range []struct {
		name string
		edit func(*Request)
	}{
		{"URL that is an option", func(q *Request) { q.URL = "--upload-pack=touch /dev/shm/gitlfs-csi-injected" }},
		{"URL with another transport", func(q *Request) { q.URL = "ext::sh -c touch% /dev/shm/gitlfs-csi-injected" }},
		{"URL of a local path", func(q *Request) { q.URL = "/etc" }},
		{"URL with a password", func(q *Request) { q.URL = "https://user:secret@git.example.test/repo.git" }},
		{"branch that is an option", func(q *Request) { q.Commit, q.Branch = "", "--upload-pack=touch /dev/shm/gitlfs-csi-injected" }},
		{"branch with a space", func(q *Request) { q.Commit, q.Branch = "", "main --upload-pack=x" }},
		{"commit that is an option", func(q *Request) { q.Commit = "--help" }},
		{"commit id cut short", func(q *Request) { q.Commit = good.tip[:12] }},
		{"commit id in upper case", func(q *Request) { q.Commit = strings.ToUpper(good.tip) }},
		{"tag that is an option", func(q *Request) { q.Commit, q.Tag = "", "--upload-pack=touch /dev/shm/gitlfs-csi-injected" }},
		{"tag and commit", func(q *Request) { q.Tag = "light" }},
		{"tag and branch", func(q *Request) { q.Commit, q.Branch, q.Tag = "", "main", "light" }},
		{"nothing to check out", func(q *Request) { q.Commit = "" }},
		{"a no-progress time under a second", func(q *Request) { q.NoProgress = 500 * time.Millisecond }},
		{"a no-progress time with a fraction of a second", func(q *Request) { q.NoProgress = 1500 * time.Millisecond }},
		{"an LFS URL of another transport", func(q *Request) { q.LFSURL = "ext::sh -c x" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := request(t, good.url)
			req.Commit = good.tip
			tc.edit(&req)
			if _, err := r.Clone(testCtx(t), req); !errors.Is(err, ErrInvalid) {
				t.Fatalf("want ErrInvalid, got %v", err)
			}
			absent(t, req)
			if _, err := os.Lstat("/dev/shm/gitlfs-csi-injected"); err == nil {
				os.Remove("/dev/shm/gitlfs-csi-injected")
				t.Fatal("a command from the value ran")
			}
		})
	}
}

func TestCloneOfWhatTheRepositoryDoesNotHave(t *testing.T) {
	r := testRunner(t, 0)
	for _, repo := range repositories(t) {
		t.Run(repo.name+"/branch", func(t *testing.T) {
			req := request(t, repo.url)
			req.Branch = "no-such-branch"
			if _, err := r.Clone(testCtx(t), req); !errors.Is(err, ErrNoRef) {
				t.Fatalf("want ErrNoRef, got %v", err)
			}
			absent(t, req)
		})
		t.Run(repo.name+"/tag", func(t *testing.T) {
			req := request(t, repo.url)
			req.Tag = "no-such-tag"
			if _, err := r.Clone(testCtx(t), req); !errors.Is(err, ErrNoRef) {
				t.Fatalf("want ErrNoRef, got %v", err)
			}
			absent(t, req)
		})
		t.Run(repo.name+"/commit", func(t *testing.T) {
			req := request(t, repo.url)
			req.Commit = strings.Repeat("ab", len(repo.tip)/2)
			_, err := r.Clone(testCtx(t), req)
			if ge, ok := errors.AsType[*Error](err); !ok || ge.Command != "fetch" {
				t.Fatalf("want a failed fetch, got %v", err)
			}
			absent(t, req)
		})
	}
}

// The repositories are private. Without a credential, or with one that is for another server,
// nothing is cloned.
func TestCloneNeedsACredentialForTheServer(t *testing.T) {
	r := testRunner(t, 0)
	repo := repositories(t)[0]
	for _, tc := range []struct {
		name string
		edit func(*Request)
	}{
		{"no credential", func(q *Request) { q.Credentials = nil }},
		{"a credential for another server", func(q *Request) { q.Credentials[0].URL = "https://git.example.test" }},
		{"a wrong password", func(q *Request) { q.Credentials[0].Password = "not-the-password" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := request(t, repo.url)
			req.Commit = repo.tip
			tc.edit(&req)
			_, err := r.Clone(testCtx(t), req)
			if _, ok := errors.AsType[*Error](err); !ok {
				t.Fatalf("want a failed git command, got %v", err)
			}
			if strings.Contains(err.Error(), mustEnv(t, "LFSCSI_TEST_GIT_PASSWORD")) {
				t.Fatal("the error contains the password")
			}
			absent(t, req)
		})
	}
}

// silentServer accepts connections and never answers.
func silentServer(t *testing.T) string {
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

// children returns the processes this test process has started that are still there, with
// their arguments and environment.
func children(t *testing.T) map[int]string {
	t.Helper()
	found := map[int]string{}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	self := strconv.Itoa(os.Getpid())
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		if err != nil {
			continue
		}
		// The fields after the command name, which is in parentheses and may hold spaces.
		fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
		if len(fields) < 2 || fields[1] != self || fields[0] == "Z" {
			continue
		}
		cmdline, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		environ, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "environ"))
		found[pid] = string(cmdline) + "\x00" + string(environ)
	}
	return found
}

// A server that stops answering ends the clone after the no-progress time. While git waits,
// neither its arguments nor its environment hold the password.
func TestCloneStopsWithoutProgressAndHidesThePassword(t *testing.T) {
	r := testRunner(t, 3*time.Second)
	req := request(t, silentServer(t))
	req.Commit = strings.Repeat("ab", 20)
	const planted = "planted-password-5c1f0e"
	req.Credentials = []askpass.Credential{{URL: serverOf(t, req.URL), Username: "someone", Password: planted}}

	type result struct {
		err  error
		took time.Duration
	}
	done := make(chan result, 1)
	start := time.Now()
	go func() {
		_, err := r.Clone(testCtx(t), req)
		done <- result{err, time.Since(start)}
	}()

	sawGit := false
	for waiting := true; waiting; {
		select {
		case res := <-done:
			if !sawGit {
				t.Fatal("git was never seen running")
			}
			ge, ok := errors.AsType[*Error](res.err)
			if !ok || ge.Command != "fetch" {
				t.Fatalf("want a failed fetch, got %v", res.err)
			}
			if res.took > 60*time.Second {
				t.Fatalf("the clone took %s to stop with a no-progress time of 3s", res.took)
			}
			t.Logf("stopped after %s: %s", res.took.Round(time.Second), strings.TrimSpace(ge.Stderr))
			waiting = false
		case <-time.After(200 * time.Millisecond):
			for pid, seen := range children(t) {
				sawGit = true
				if strings.Contains(seen, planted) {
					t.Fatalf("process %d holds the password in its arguments or environment", pid)
				}
			}
		}
	}
	absent(t, req)
}

// Cancelling ends git and everything it started.
func TestCancelStopsGit(t *testing.T) {
	r := testRunner(t, 0)
	req := request(t, silentServer(t))
	req.Commit = strings.Repeat("ab", 20)
	req.Credentials = nil
	ctx, cancel := context.WithCancel(testCtx(t))
	done := make(chan error, 1)
	go func() {
		_, err := r.Clone(ctx, req)
		done <- err
	}()
	deadline := time.Now().Add(30 * time.Second)
	for len(children(t)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("git did not start")
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
	case <-time.After(stopWait + 20*time.Second):
		t.Fatal("the clone did not return after it was cancelled")
	}
	if left := children(t); len(left) != 0 {
		t.Fatalf("%d processes are left after the cancel", len(left))
	}
	absent(t, req)
}

// lsRemote returns the commit a ref of the test repository points at, asked with plain git.
func lsRemote(t *testing.T, repositoryURL, ref string) string {
	t.Helper()
	u, err := url.Parse(repositoryURL)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(mustEnv(t, "LFSCSI_TEST_GIT_USERNAME"), mustEnv(t, "LFSCSI_TEST_GIT_PASSWORD"))
	cmd := exec.Command("git", "ls-remote", u.String(), ref, ref+"^{}")
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	commit := ""
	for line := range strings.Lines(string(out)) {
		if id, name, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok && (commit == "" || strings.HasSuffix(name, "^{}")) {
			commit = id
		}
	}
	if commit == "" {
		t.Fatalf("the test repository has no %s", ref)
	}
	return commit
}

// A tag gives the commit it stands for, whether it is only a name or has a tag object.
func TestCloneOfATag(t *testing.T) {
	r := testRunner(t, 0)
	for _, repo := range repositories(t) {
		for _, tag := range []string{mustEnv(t, "LFSCSI_TEST_TAG"), mustEnv(t, "LFSCSI_TEST_ANNOTATED_TAG")} {
			t.Run(repo.name+"/"+tag, func(t *testing.T) {
				want := lsRemote(t, repo.url, "refs/tags/"+tag)
				req := request(t, repo.url)
				req.Tag = tag
				commit, err := r.Clone(testCtx(t), req)
				if err != nil {
					t.Fatal(err)
				}
				if commit != want {
					t.Fatalf("cloned commit %s, want %s", commit, want)
				}
				if got, plain := listing(t, req.Tree), listing(t, plainClone(t, repo.url, want)); !slices.Equal(got, plain) {
					t.Fatalf("the tree differs from a plain clone of %s", want)
				}
			})
		}
	}
}

// A commit given together with a branch is checked out when the branch contains it, and
// refused when it does not.
func TestCommitWithBranch(t *testing.T) {
	r := testRunner(t, 0)
	main, moving := mustEnv(t, "LFSCSI_TEST_BRANCH"), mustEnv(t, "LFSCSI_TEST_MOVING_BRANCH")
	for _, repo := range repositories(t) {
		older := repo.nonTip[0]
		t.Run(repo.name+"/on the branch", func(t *testing.T) {
			for _, commit := range []string{older, repo.tip} {
				req := request(t, repo.url)
				req.Commit, req.Branch = commit, main
				got, err := r.Clone(testCtx(t), req)
				if err != nil || got != commit {
					t.Fatalf("commit %s on %s: got %s, %v", commit, main, got, err)
				}
			}
		})
		t.Run(repo.name+"/not on the branch", func(t *testing.T) {
			// The moving branch starts at the first commit; the tip of main is not on it.
			req := request(t, repo.url)
			req.Commit, req.Branch = repo.tip, moving
			if _, err := r.Clone(testCtx(t), req); !errors.Is(err, ErrNotOnBranch) {
				t.Fatalf("want ErrNotOnBranch, got %v", err)
			}
			absent(t, req)
		})
		t.Run(repo.name+"/a commit the repository does not have", func(t *testing.T) {
			req := request(t, repo.url)
			req.Commit, req.Branch = strings.Repeat("ab", len(repo.tip)/2), main
			if _, err := r.Clone(testCtx(t), req); !errors.Is(err, ErrNotOnBranch) {
				t.Fatalf("want ErrNotOnBranch, got %v", err)
			}
			absent(t, req)
		})
		t.Run(repo.name+"/a branch the repository does not have", func(t *testing.T) {
			req := request(t, repo.url)
			req.Commit, req.Branch = repo.tip, "no-such-branch"
			if _, err := r.Clone(testCtx(t), req); !errors.Is(err, ErrNoRef) {
				t.Fatalf("want ErrNoRef, got %v", err)
			}
			absent(t, req)
		})
	}
}

// A branch is looked up when the clone starts: after the branch has moved, a new clone gets
// the new tip, and a tree cloned before keeps its files.
func TestCloneFollowsABranchThatMoved(t *testing.T) {
	r := testRunner(t, 0)
	moving := mustEnv(t, "LFSCSI_TEST_MOVING_BRANCH")
	for _, repo := range repositories(t) {
		t.Run(repo.name, func(t *testing.T) {
			start := lsRemote(t, repo.url, "refs/heads/"+moving)
			target := repo.nonTip[0]
			if start == target {
				t.Fatalf("the moving branch is already at %s", target)
			}
			before := request(t, repo.url)
			before.Branch = moving
			if got, err := r.Clone(testCtx(t), before); err != nil || got != start {
				t.Fatalf("before the move: got %s, %v; want %s", got, err, start)
			}
			kept := listing(t, before.Tree)

			moveBranch(t, repo.url, moving, target)
			t.Cleanup(func() { moveBranch(t, repo.url, moving, start) })

			after := request(t, repo.url)
			after.Branch = moving
			if got, err := r.Clone(testCtx(t), after); err != nil || got != target {
				t.Fatalf("after the move: got %s, %v; want %s", got, err, target)
			}
			if slices.Equal(listing(t, after.Tree), kept) {
				t.Fatal("the new clone has the files of the old tip")
			}
			if !slices.Equal(listing(t, before.Tree), kept) {
				t.Fatal("the tree cloned before the move changed")
			}
		})
	}
}

// moveBranch points a branch of the test repository at another commit, with plain git.
func moveBranch(t *testing.T, repositoryURL, branch, commit string) {
	t.Helper()
	u, err := url.Parse(repositoryURL)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(mustEnv(t, "LFSCSI_TEST_GIT_USERNAME"), mustEnv(t, "LFSCSI_TEST_GIT_PASSWORD"))
	dir := filepath.Join(t.TempDir(), "push")
	for _, args := range [][]string{
		{"init", "--quiet", "--bare", "--object-format=" + formatOf(commit), dir},
		{"--git-dir=" + dir, "fetch", "--quiet", u.String(), commit},
		{"--git-dir=" + dir, "push", "--quiet", "--force", u.String(), commit + ":refs/heads/" + branch},
	} {
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", args[len(args)-3], err, bytes.ReplaceAll(out, []byte(mustEnv(t, "LFSCSI_TEST_GIT_PASSWORD")), []byte("<password>")))
		}
	}
}

// Git's messages for the failures a clone can meet are told apart.
func TestReasons(t *testing.T) {
	r := testRunner(t, 0)
	repo := repositories(t)[0]
	server := serverOf(t, repo.url)
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	nothingListens := "http://" + closed.Addr().String() + "/repo.git"
	closed.Close()
	for _, tc := range []struct {
		name string
		edit func(*Request)
		want Reason
	}{
		{"a wrong password", func(q *Request) { q.Credentials[0].Password = "not-the-password" }, ReasonCredential},
		{"no credential", func(q *Request) { q.Credentials = nil }, ReasonCredential},
		{"a credential for another server", func(q *Request) { q.Credentials[0].URL = "https://git.example.test" }, ReasonCredential},
		{"a repository the server does not have", func(q *Request) { q.URL = server + "/tester/absent.git" }, ReasonNoRepository},
		{"a commit the repository does not have", func(q *Request) { q.Commit = strings.Repeat("ab", 20) }, ReasonNoCommit},
		{"a port nothing listens on", func(q *Request) { q.URL = nothingListens }, ReasonUnreachable},
		{"a host name that does not resolve", func(q *Request) { q.URL = "http://no-such-host.invalid/repo.git" }, ReasonUnreachable},
		{"a server that goes silent", func(q *Request) { q.URL, q.NoProgress = silentServer(t), 3*time.Second }, ReasonUnreachable},
		{"an LFS endpoint that does not exist", func(q *Request) { q.LFSURL = server + "/tester/absent.git/info/lfs" }, ReasonLFS},
		{"a server that answers 403", func(q *Request) { q.URL, q.Credentials = answering(t, http.StatusForbidden)+"/team/repo.git", nil }, ReasonForbidden},
		{"a server that answers 429", func(q *Request) {
			q.URL, q.Credentials = answering(t, http.StatusTooManyRequests)+"/team/repo.git", nil
		}, ReasonServer},
		{"a server that answers 500", func(q *Request) {
			q.URL, q.Credentials = answering(t, http.StatusInternalServerError)+"/team/repo.git", nil
		}, ReasonServer},
		{"a server that answers 503", func(q *Request) {
			q.URL, q.Credentials = answering(t, http.StatusServiceUnavailable)+"/team/repo.git", nil
		}, ReasonServer},
		{"a page that is no repository", func(q *Request) { q.URL, q.Credentials = answering(t, http.StatusOK)+"/team/repo.git", nil }, ReasonNoRepository},
		{"a certificate that nobody the node trusts has signed", func(q *Request) { q.URL, q.Credentials = untrustedTLS(t)+"/team/repo.git", nil }, ReasonCertificate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := request(t, repo.url)
			req.Commit = repo.tip
			tc.edit(&req)
			_, err := r.Clone(testCtx(t), req)
			ge, ok := errors.AsType[*Error](err)
			if !ok {
				t.Fatalf("want a failed git command, got %v", err)
			}
			if got := ge.Reason(); got != tc.want {
				t.Fatalf("reason %d, want %d; git said: %s", got, tc.want, strings.TrimSpace(ge.Stderr))
			}
			absent(t, req)
		})
	}
}

// The LFS endpoint given in the request is the one git-lfs uses.
func TestCloneWithAnLFSURL(t *testing.T) {
	r := testRunner(t, 0)
	repo := repositories(t)[0]
	req := request(t, repo.url)
	req.Commit = repo.tip
	req.LFSURL = mustEnv(t, "LFSCSI_TEST_LFS_URL")
	if _, err := r.Clone(testCtx(t), req); err != nil {
		t.Fatal(err)
	}
	if got, want := listing(t, req.Tree), listing(t, plainClone(t, repo.url, repo.tip)); !slices.Equal(got, want) {
		t.Fatal("the tree differs from a plain clone")
	}
	bad := request(t, repo.url)
	bad.Commit, bad.LFSURL = repo.tip, "ext::sh -c x"
	if _, err := r.Clone(testCtx(t), bad); !errors.Is(err, ErrInvalid) {
		t.Fatalf("want ErrInvalid for an LFS URL that is not http, got %v", err)
	}
}

// Git and git-lfs name the repository when they ask, so of the credentials for a server the one
// closest to the repository is used, and one for another repository is not.
func TestCloneTakesTheCredentialClosestToTheRepository(t *testing.T) {
	r := testRunner(t, 0)
	repo := repositories(t)[0]
	good := credentials(t)[0]
	wrong := good
	wrong.Password = "not-the-password"
	at := func(c askpass.Credential, url string) askpass.Credential {
		c.URL = url
		return c
	}
	server := serverOf(t, repo.url)
	owner := repo.url[:strings.LastIndex(repo.url, "/")]
	another := owner + "/another.git"
	want := listing(t, plainClone(t, repo.url, repo.tip))
	for _, tc := range []struct {
		name        string
		credentials []askpass.Credential
		cloned      bool
	}{
		{"the repository's own, not the server's", []askpass.Credential{at(wrong, server), at(good, repo.url)}, true},
		{"the same two in the other order", []askpass.Credential{at(good, repo.url), at(wrong, server)}, true},
		{"the owner's, not the server's", []askpass.Credential{at(wrong, server), at(good, owner)}, true},
		{"the repository's own, not the owner's", []askpass.Credential{at(wrong, owner), at(good, repo.url)}, true},
		{"the server's, not another repository's", []askpass.Credential{at(good, server), at(wrong, another)}, true},
		{"the server's wrong one is not passed over", []askpass.Credential{at(wrong, repo.url), at(good, server)}, false},
		{"only another repository's", []askpass.Credential{at(good, another)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := request(t, repo.url)
			req.Commit, req.Credentials = repo.tip, tc.credentials
			_, err := r.Clone(testCtx(t), req)
			if !tc.cloned {
				if ge, ok := errors.AsType[*Error](err); !ok || ge.Reason() != ReasonCredential {
					t.Fatalf("want a clone refused for its credential, got %v", err)
				}
				absent(t, req)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			// The files in LFS are there, so git-lfs got the credential too.
			if got := listing(t, req.Tree); !slices.Equal(got, want) {
				t.Fatal("the tree differs from a plain clone")
			}
		})
	}
	t.Run("two credentials for one URL", func(t *testing.T) {
		req := request(t, repo.url)
		req.Commit, req.Credentials = repo.tip, []askpass.Credential{at(good, server), at(wrong, server+"/")}
		if _, err := r.Clone(testCtx(t), req); !errors.Is(err, ErrInvalid) {
			t.Fatalf("want ErrInvalid, got %v", err)
		}
		absent(t, req)
	})
}

// Resolve gives the commit that Clone would check out, and leaves nothing behind.
func TestResolve(t *testing.T) {
	r := testRunner(t, 0)
	main, moving := mustEnv(t, "LFSCSI_TEST_BRANCH"), mustEnv(t, "LFSCSI_TEST_MOVING_BRANCH")
	for _, repo := range repositories(t) {
		older := repo.nonTip[0]
		for _, tc := range []struct {
			name string
			edit func(*Request)
			want string
		}{
			{"a branch", func(q *Request) { q.Branch = main }, repo.tip},
			{"a tag", func(q *Request) { q.Tag = mustEnv(t, "LFSCSI_TEST_TAG") }, lsRemote(t, repo.url, "refs/tags/"+mustEnv(t, "LFSCSI_TEST_TAG"))},
			{"a tag with a tag object", func(q *Request) { q.Tag = mustEnv(t, "LFSCSI_TEST_ANNOTATED_TAG") }, lsRemote(t, repo.url, "refs/tags/"+mustEnv(t, "LFSCSI_TEST_ANNOTATED_TAG"))},
			{"a commit on its branch", func(q *Request) { q.Commit, q.Branch = older, main }, older},
			{"a commit alone", func(q *Request) { q.Commit = older }, older},
		} {
			t.Run(repo.name+"/"+tc.name, func(t *testing.T) {
				req := request(t, repo.url)
				tc.edit(&req)
				got, err := r.Resolve(testCtx(t), req)
				if err != nil || got != tc.want {
					t.Fatalf("got %q, %v; want %q", got, err, tc.want)
				}
				absent(t, req)
			})
		}
		t.Run(repo.name+"/a commit that is not on the branch", func(t *testing.T) {
			req := request(t, repo.url)
			req.Commit, req.Branch = repo.tip, moving
			if _, err := r.Resolve(testCtx(t), req); !errors.Is(err, ErrNotOnBranch) {
				t.Fatalf("want ErrNotOnBranch, got %v", err)
			}
			absent(t, req)
		})
		t.Run(repo.name+"/a branch the repository does not have", func(t *testing.T) {
			req := request(t, repo.url)
			req.Branch = "no-such-branch"
			if _, err := r.Resolve(testCtx(t), req); !errors.Is(err, ErrNoRef) {
				t.Fatalf("want ErrNoRef, got %v", err)
			}
			absent(t, req)
		})
	}
	// A commit that is named alone is not looked up: no server is asked.
	req := request(t, "http://no-such-host.invalid/team/repo.git")
	req.Commit, req.Credentials = strings.Repeat("ab", 20), nil
	if got, err := r.Resolve(testCtx(t), req); err != nil || got != req.Commit {
		t.Fatalf("a commit alone: %q, %v", got, err)
	}
	// A request that names nothing is refused as by Clone, and a branch needs the credential.
	bad := request(t, repositories(t)[0].url)
	if _, err := r.Resolve(testCtx(t), bad); !errors.Is(err, ErrInvalid) {
		t.Fatalf("want ErrInvalid, got %v", err)
	}
	bad.Branch, bad.Credentials = main, nil
	if _, err := r.Resolve(testCtx(t), bad); err == nil {
		t.Fatal("a branch of a private repository was looked up without a credential")
	} else if ge, ok := errors.AsType[*Error](err); !ok || ge.Reason() != ReasonCredential {
		t.Fatalf("want a lookup refused for its credential, got %v", err)
	}
}

// The files of a clone have the checksums that the repository itself lists: the files in LFS
// are the ones their pointers name, whatever a plain clone would have made of them.
func TestCloneMatchesTheChecksumsInTheRepository(t *testing.T) {
	r := testRunner(t, 0)
	manifest := mustEnv(t, "LFSCSI_TEST_MANIFEST")
	for _, repo := range repositories(t) {
		t.Run(repo.name, func(t *testing.T) {
			req := request(t, repo.url)
			req.Commit = repo.tip
			if _, err := r.Clone(testCtx(t), req); err != nil {
				t.Fatal(err)
			}
			list, err := os.ReadFile(filepath.Join(req.Tree, manifest))
			if err != nil {
				t.Fatal(err)
			}
			dir, checked, inLFS := filepath.Dir(filepath.Join(req.Tree, manifest)), 0, 0
			for line := range strings.Lines(string(list)) {
				want, name, ok := strings.Cut(strings.TrimSpace(line), "  ")
				if !ok {
					t.Fatalf("line %q of the list is not a checksum and a name", line)
				}
				content, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				if got := sha256.Sum256(content); hex.EncodeToString(got[:]) != want {
					t.Errorf("%s has the checksum %x, the repository lists %s", name, got, want)
				}
				checked++
				if strings.HasSuffix(name, ".bin") {
					inLFS++
				}
			}
			if checked < 4 || inLFS < 2 {
				t.Fatalf("the list names %d files, %d of them in LFS", checked, inLFS)
			}
		})
	}
}

// A repository that was renamed is cloned through its old URL, which the server answers with a
// redirect.
// Git follows the server's redirect from a repository's old URL. Git LFS goes on asking the old
// URL, and the test server answers there with 404, as it does for a plain git clone: so the
// commit cloned here is the one without LFS files.
func TestCloneFollowsARedirect(t *testing.T) {
	r := testRunner(t, 0)
	repo := repositories(t)[0]
	req := request(t, mustEnv(t, "LFSCSI_TEST_GIT_REDIRECT_URL"))
	req.Commit = repo.nonTip[0]
	if _, err := r.Clone(testCtx(t), req); err != nil {
		t.Fatal(err)
	}
	if got, want := listing(t, req.Tree), listing(t, plainClone(t, repo.url, req.Commit)); !slices.Equal(got, want) {
		t.Fatal("the tree differs from a plain clone of the repository under its present name")
	}
}

// answering returns the URL of an HTTP server that answers every request with one status and a
// text of its own, which git passes on.
func answering(t *testing.T, status int) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		fmt.Fprintln(w, "Authentication failed for 'the words of the server'")
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// untrustedTLS returns the URL of an HTTPS server whose certificate is signed by an authority
// that only the server knows.
func untrustedTLS(t *testing.T) string {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(server.Close)
	return server.URL
}

func TestHTTPStatus(t *testing.T) {
	for stderr, want := range map[string]int{
		"fatal: unable to access 'https://git.example.test/x.git/': The requested URL returned error: 503\n":               503,
		"remote: The requested URL returned error: 403\nfatal: repository 'https://git.example.test/x.git/' not found\n":   0,
		"remote: busy\nfatal: unable to access 'https://git.example.test/x.git/': The requested URL returned error: 429\n": 429,
		"fatal: unable to access 'https://git.example.test/x.git/': Could not resolve host: git.example.test\n":            0,
		"": 0,
	} {
		if got := (&Error{Stderr: stderr}).HTTPStatus(); got != want {
			t.Errorf("%q: status %d, want %d", stderr, got, want)
		}
	}
}
