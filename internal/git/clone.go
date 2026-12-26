package git

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/askpass"
)

var (
	// ErrInvalid is wrapped by the error for a request whose values git is not given.
	ErrInvalid = errors.New("invalid clone request")
	// ErrNoRef is wrapped by the error for a branch or tag the repository does not have.
	ErrNoRef = errors.New("the repository has no such branch or tag")
	// ErrNotOnBranch is wrapped by the error for a commit that the named branch does not
	// contain.
	ErrNotOnBranch = errors.New("the commit is not on the branch")
)

// Request names a commit and where its files go.
type Request struct {
	// URL is the repository's http or https URL.
	URL string
	// What to check out: Commit, the full id of a commit; or Branch or Tag, a name that is
	// looked up when the clone starts. Exactly one is set, except that Commit may come with
	// Branch: the commit is then checked out and has to be on that branch.
	Commit string
	Branch string
	Tag    string
	// Tree is the directory the commit's files are written to. Scratch holds git's own files
	// while the clone runs and is removed when it ends. Neither exists yet; their parents do.
	Tree    string
	Scratch string
	// LFSURL is the LFS endpoint. Empty leaves it to git-lfs: the repository's .lfsconfig, or
	// the repository URL followed by /info/lfs.
	LFSURL string
	// Credentials are what git and git-lfs may get when a server asks: each URL gets the
	// credential whose own URL is that URL or the closest one above it, and no other. None
	// sends none.
	Credentials []askpass.Credential
	// NoProgress is how long this clone may make no progress, in whole seconds. Zero keeps the
	// Runner's time.
	NoProgress time.Duration
}

var commitPattern = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// formatOf returns the object format of a repository whose commit ids look like id.
func formatOf(id string) string {
	if len(id) == 64 {
		return "sha256"
	}
	return "sha1"
}

func checkURL(raw string) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return fmt.Errorf("%w: the repository URL does not parse", ErrInvalid)
	case u.Scheme != "http" && u.Scheme != "https":
		return fmt.Errorf("%w: the repository URL must start with http:// or https://", ErrInvalid)
	case u.Host == "":
		return fmt.Errorf("%w: the repository URL has no host", ErrInvalid)
	case u.User != nil:
		return fmt.Errorf("%w: the repository URL must not carry a user name or password", ErrInvalid)
	case u.RawQuery != "" || u.Fragment != "":
		return fmt.Errorf("%w: the repository URL must not have a query or a fragment", ErrInvalid)
	}
	return nil
}

// Validate checks what a request says about the repository and about what to check out. It does
// not run git and does not look at the directories. Clone starts with the same check.
func (req Request) Validate() error {
	if err := checkURL(req.URL); err != nil {
		return err
	}
	switch {
	case req.Commit == "" && req.Branch == "" && req.Tag == "":
		return fmt.Errorf("%w: one of commit, branch and tag is needed", ErrInvalid)
	case req.Tag != "" && (req.Commit != "" || req.Branch != ""):
		return fmt.Errorf("%w: a tag cannot be combined with a commit or a branch", ErrInvalid)
	case req.Commit != "" && !commitPattern.MatchString(req.Commit):
		return fmt.Errorf("%w: %q is not a full commit id of 40 or 64 lower-case hex characters", ErrInvalid, req.Commit)
	case strings.HasPrefix(req.Branch, "-") || strings.HasPrefix(req.Tag, "-"):
		return fmt.Errorf("%w: a branch or tag name cannot start with a dash", ErrInvalid)
	case req.NoProgress != 0 && (req.NoProgress < time.Second || req.NoProgress%time.Second != 0):
		// Git counts this time in seconds; a fraction of one would switch the check off.
		return fmt.Errorf("%w: the no-progress time %s is not a whole number of seconds, one or more", ErrInvalid, req.NoProgress)
	}
	if req.LFSURL != "" {
		if err := checkURL(req.LFSURL); err != nil {
			return fmt.Errorf("LFS URL: %w", err)
		}
	}
	return nil
}

// begin prepares what the commands of one request share: git's environment, with the request's
// credentials behind the askpass program, and the scratch directory. The function it returns
// takes both away again.
func (r *Runner) begin(req Request) (env []string, end func(), err error) {
	noProgress := req.NoProgress
	if noProgress == 0 {
		noProgress = r.noProgress
	}
	forget := func() {}
	var extra []string
	if len(req.Credentials) > 0 {
		id, err := r.askpass.Add(req.Credentials)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		forget = func() { r.askpass.Remove(id) }
		extra = r.askpass.Environ(id, r.program)
	}
	if err := r.mkdir(req.Scratch, 0o700); err != nil {
		forget()
		return nil, nil, err
	}
	return r.environ(noProgress, req.LFSURL, extra), func() {
		os.RemoveAll(req.Scratch)
		forget()
	}, nil
}

// commit returns the commit a request stands for: the one it names, after the check that the
// branch contains it when a branch is named too, or the one its branch or tag points at now.
func (r *Runner) commit(ctx context.Context, env []string, req Request) (string, error) {
	switch {
	case req.Tag != "":
		return r.resolve(ctx, req.Scratch, env, req.URL, "refs/tags/"+req.Tag)
	case req.Commit == "":
		return r.resolve(ctx, req.Scratch, env, req.URL, "refs/heads/"+req.Branch)
	case req.Branch != "":
		return req.Commit, r.onBranch(ctx, req.Scratch, env, req.URL, req.Commit, req.Branch)
	}
	return req.Commit, nil
}

// Resolve returns the commit a request stands for, without fetching any of its files: the
// commit the request names, after the check that the branch contains it when a branch is named
// too, or the commit its branch or tag points at now. A commit that is named alone is returned
// as it is, and the server is not asked. req.Tree is not used; req.Scratch is, as in Clone.
func (r *Runner) Resolve(ctx context.Context, req Request) (string, error) {
	if err := req.Validate(); err != nil {
		return "", err
	}
	env, end, err := r.begin(req)
	if err != nil {
		return "", err
	}
	defer end()
	return r.commit(ctx, env, req)
}

// Clone writes the files of one commit to req.Tree and returns the commit's id. After an error
// neither req.Tree nor req.Scratch is left.
func (r *Runner) Clone(ctx context.Context, req Request) (string, error) {
	if err := req.Validate(); err != nil {
		return "", err
	}
	env, end, err := r.begin(req)
	if err != nil {
		return "", err
	}
	defer end()
	commit, err := r.commit(ctx, env, req)
	if err != nil {
		return "", err
	}
	gitDir := filepath.Join(req.Scratch, "git")
	if _, err := r.run(ctx, req.Scratch, env, "init", "--quiet", "--bare", "--object-format="+formatOf(commit), "--template=", gitDir); err != nil {
		return "", err
	}
	if _, err := r.run(ctx, req.Scratch, env, "--git-dir="+gitDir, "fetch", "--quiet", "--depth=1", "--no-tags", "--end-of-options", req.URL, commit); err != nil {
		return "", err
	}
	if err := r.mkdir(req.Tree, 0o755); err != nil {
		return "", err
	}
	// The files stored in LFS are fetched here, by git-lfs as git's filter.
	if _, err := r.run(ctx, req.Scratch, env, "--git-dir="+gitDir, "--work-tree="+req.Tree, "checkout", "--quiet", "--force", "--detach", commit); err != nil {
		os.RemoveAll(req.Tree)
		return "", err
	}
	return commit, nil
}

// resolve asks the server for the commit a branch or tag, given as a full ref name, points at.
func (r *Runner) resolve(ctx context.Context, dir string, env []string, repository, ref string) (string, error) {
	// Git's own rule for what a branch or tag may be called.
	if _, err := r.run(ctx, dir, env, "check-ref-format", ref); err != nil {
		return "", fmt.Errorf("%w: %q is not a valid name", ErrInvalid, ref)
	}
	// A tag with a tag object of its own is listed twice: once with the id of that object, and
	// once, the name followed by ^{}, with the commit it stands for.
	peeled := ref + "^{}"
	out, err := r.run(ctx, dir, env, "ls-remote", "--end-of-options", repository, ref, peeled)
	if err != nil {
		return "", err
	}
	commit := ""
	for line := range strings.Lines(string(out)) {
		id, name, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "\t")
		if !ok || !commitPattern.MatchString(id) {
			continue
		}
		if name == peeled {
			return id, nil
		}
		if name == ref {
			commit = id
		}
	}
	if commit == "" {
		return "", fmt.Errorf("%w: %s", ErrNoRef, ref)
	}
	return commit, nil
}

// onBranch fails with ErrNotOnBranch unless the branch contains the commit. It fetches the
// branch's commits, without their files where the server can leave them out.
func (r *Runner) onBranch(ctx context.Context, dir string, env []string, repository, commit, branch string) error {
	ref := "refs/heads/" + branch
	if _, err := r.run(ctx, dir, env, "check-ref-format", ref); err != nil {
		return fmt.Errorf("%w: %q is not a valid name", ErrInvalid, ref)
	}
	gitDir := filepath.Join(dir, "history")
	defer os.RemoveAll(gitDir)
	if _, err := r.run(ctx, dir, env, "init", "--quiet", "--bare", "--object-format="+formatOf(commit), "--template=", gitDir); err != nil {
		return err
	}
	if _, err := r.run(ctx, dir, env, "--git-dir="+gitDir, "fetch", "--quiet", "--no-tags", "--filter=tree:0", "--end-of-options", repository, ref); err != nil {
		if ge, ok := errors.AsType[*Error](err); ok && strings.Contains(ge.Stderr, "couldn't find remote ref") {
			return fmt.Errorf("%w: %s", ErrNoRef, ref)
		}
		return err
	}
	_, err := r.run(ctx, dir, env, "--git-dir="+gitDir, "merge-base", "--is-ancestor", commit, "FETCH_HEAD")
	if ge, ok := errors.AsType[*Error](err); ok && ctx.Err() == nil {
		// Exit 1: not an ancestor. Exit 128: the branch's history does not hold the commit at all.
		if ge.Exit == 1 || ge.Exit == 128 {
			return fmt.Errorf("%w: commit %s, branch %q", ErrNotOnBranch, commit, branch)
		}
	}
	return err
}

// mkdir creates a directory that git, as the user it runs as, may write to.
func (r *Runner) mkdir(path string, mode os.FileMode) error {
	if err := os.Mkdir(path, mode); err != nil {
		return fmt.Errorf("git: %w", err)
	}
	if r.user == nil {
		return nil
	}
	if err := os.Chown(path, int(r.user.UID), int(r.user.GID)); err != nil {
		os.Remove(path)
		return fmt.Errorf("git: %w", err)
	}
	return nil
}
