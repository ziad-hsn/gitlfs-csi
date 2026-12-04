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
	// ErrNoBranch is wrapped by the error for a branch the repository does not have.
	ErrNoBranch = errors.New("the repository has no such branch")
)

// Request names a commit and where its files go.
type Request struct {
	// URL is the repository's http or https URL.
	URL string
	// Commit is the full id of the commit to check out. Branch is a branch whose tip, as it is
	// when the clone starts, is checked out. Exactly one of the two is set.
	Commit string
	Branch string
	// Tree is the directory the commit's files are written to. Scratch holds git's own files
	// while the clone runs and is removed when it ends. Neither exists yet; their parents do.
	Tree    string
	Scratch string
	// Credential is what git and git-lfs get when one of its servers asks. Nil sends none.
	Credential *askpass.Credential
	// NoProgress is how long this clone may make no progress. Zero keeps the Runner's time.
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

// Clone writes the files of one commit to req.Tree and returns the commit's id. After an error
// neither req.Tree nor req.Scratch is left.
func (r *Runner) Clone(ctx context.Context, req Request) (commit string, err error) {
	if err := checkURL(req.URL); err != nil {
		return "", err
	}
	switch {
	case (req.Commit == "") == (req.Branch == ""):
		return "", fmt.Errorf("%w: exactly one of commit and branch is needed", ErrInvalid)
	case req.Commit != "" && !commitPattern.MatchString(req.Commit):
		return "", fmt.Errorf("%w: %q is not a full commit id of 40 or 64 lower-case hex characters", ErrInvalid, req.Commit)
	case strings.HasPrefix(req.Branch, "-"):
		return "", fmt.Errorf("%w: branch %q starts with a dash", ErrInvalid, req.Branch)
	}
	noProgress := req.NoProgress
	if noProgress == 0 {
		noProgress = r.noProgress
	}
	var extra []string
	if req.Credential != nil {
		id, err := r.askpass.Add(*req.Credential)
		if err != nil {
			return "", err
		}
		defer r.askpass.Remove(id)
		extra = r.askpass.Environ(id, r.program)
	}
	env := r.environ(noProgress, extra)

	if err := r.mkdir(req.Scratch, 0o700); err != nil {
		return "", err
	}
	defer os.RemoveAll(req.Scratch)

	commit = req.Commit
	if req.Branch != "" {
		if commit, err = r.tip(ctx, req.Scratch, env, req.URL, req.Branch); err != nil {
			return "", err
		}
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

// tip asks the server for the commit a branch points at.
func (r *Runner) tip(ctx context.Context, dir string, env []string, repository, branch string) (string, error) {
	ref := "refs/heads/" + branch
	// Git's own rule for what a branch may be called.
	if _, err := r.run(ctx, dir, env, "check-ref-format", ref); err != nil {
		return "", fmt.Errorf("%w: %q is not a valid branch name", ErrInvalid, branch)
	}
	out, err := r.run(ctx, dir, env, "ls-remote", "--end-of-options", repository, ref)
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(out)) {
		id, name, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "\t")
		if ok && name == ref && commitPattern.MatchString(id) {
			return id, nil
		}
	}
	return "", fmt.Errorf("%w: %q", ErrNoBranch, branch)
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
