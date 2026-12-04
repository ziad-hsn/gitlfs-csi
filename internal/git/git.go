// Package git brings one commit of a repository onto the node by running the git program,
// with git-lfs for the files stored in LFS.
//
// Git is started the way the projects that run it do: with a list of arguments and no shell,
// with its own process group, with an environment that is built here and not inherited, with
// user and system configuration switched off, without prompts, and with values from outside
// checked so that none can be read as an option.
package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/askpass"
)

// DefaultNoProgress is how long a clone may make no progress before it is stopped.
const DefaultNoProgress = 5 * time.Minute

const (
	// stopWait is how long git has to end after it was told to, before it is killed.
	stopWait = 10 * time.Second
	// What is kept of a command's output.
	maxStdoutBytes = 1 << 20
	maxStderrBytes = 10000
)

// User is the user git runs as.
type User struct {
	UID, GID uint32
}

// Options configures a Runner.
type Options struct {
	// User is the user git runs as. Nil runs it as the user of this process.
	User *User
	// Askpass answers git's questions for credentials, and AskpassProgram is the binary git
	// starts to ask them: one that calls askpass.Ask.
	Askpass        *askpass.Server
	AskpassProgram string
	// NoProgress is how long a clone may make no progress. Zero means DefaultNoProgress.
	NoProgress time.Duration
	Log        *slog.Logger
}

// Runner runs git. It is safe for concurrent use.
type Runner struct {
	git        string
	path       string
	user       *User
	askpass    *askpass.Server
	program    string
	noProgress time.Duration
	log        *slog.Logger
}

// New finds git and git-lfs and returns a Runner.
func New(o Options) (*Runner, error) {
	git, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("git: %w", err)
	}
	if _, err := exec.LookPath("git-lfs"); err != nil {
		return nil, fmt.Errorf("git: %w", err)
	}
	if o.Askpass == nil || o.AskpassProgram == "" || o.Log == nil {
		return nil, errors.New("git: Askpass, AskpassProgram and Log are required")
	}
	if o.NoProgress == 0 {
		o.NoProgress = DefaultNoProgress
	}
	if o.NoProgress < time.Second {
		return nil, fmt.Errorf("git: no-progress time %s is under one second", o.NoProgress)
	}
	return &Runner{
		git: git, path: os.Getenv("PATH"), user: o.User, askpass: o.Askpass, program: o.AskpassProgram,
		noProgress: o.NoProgress, log: o.Log,
	}, nil
}

// Error is a git command that failed.
type Error struct {
	// Command is the git subcommand, such as "fetch".
	Command string
	// Exit is the exit status, or -1 when git did not exit by itself.
	Exit int
	// Stderr is what git wrote to standard error, cut to its first bytes. It can contain text
	// from the server.
	Stderr string
	Err    error
}

func (e *Error) Error() string {
	return fmt.Sprintf("git %s: %v: %s", e.Command, e.Err, strings.TrimSpace(e.Stderr))
}

func (e *Error) Unwrap() error { return e.Err }

// capped keeps the first bytes written to it and drops the rest.
type capped struct {
	buf   bytes.Buffer
	limit int
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.limit - c.buf.Len(); room > 0 {
		c.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// The variables of this process that git gets. Everything else git sees is set here.
var inherited = []string{
	"LD_LIBRARY_PATH", "TZ",
	"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY", "no_proxy", "NO_PROXY", "all_proxy", "ALL_PROXY",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "GIT_SSL_CAINFO", "GIT_SSL_CAPATH",
}

// environ builds git's environment. settings are git configuration, given through the
// environment so that no configuration file is needed.
func (r *Runner) environ(noProgress time.Duration, lfsURL string, extra []string) []string {
	seconds := strconv.FormatInt(int64(noProgress/time.Second), 10)
	settings := [][2]string{
		// What "git lfs install" writes.
		{"filter.lfs.clean", "git-lfs clean -- %f"},
		{"filter.lfs.smudge", "git-lfs smudge -- %f"},
		{"filter.lfs.process", "git-lfs filter-process"},
		{"filter.lfs.required", "true"},
		// A transfer that stays under one byte a second for this long is stopped.
		{"http.lowSpeedLimit", "1"},
		{"http.lowSpeedTime", seconds},
		{"lfs.activitytimeout", seconds},
		// Git and git-lfs then name the repository when they ask for a credential, not only
		// the server, so a credential for one repository can be told from one for the server.
		{"credential.useHttpPath", "true"},
	}
	if lfsURL != "" {
		settings = append(settings, [2]string{"lfs.url", lfsURL})
	}
	env := []string{
		"PATH=" + r.path,
		// Nothing of a user's own settings or keys is used.
		"HOME=" + os.DevNull,
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_SYSTEM=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		// Messages in one language, so that they can be told apart.
		"LC_ALL=C",
		"GIT_CONFIG_COUNT=" + strconv.Itoa(len(settings)),
	}
	for i, s := range settings {
		n := strconv.Itoa(i)
		env = append(env, "GIT_CONFIG_KEY_"+n+"="+s[0], "GIT_CONFIG_VALUE_"+n+"="+s[1])
	}
	for _, name := range inherited {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	return append(env, extra...)
}

// run starts git with args in dir and waits for it. It returns what git wrote to standard
// output.
func (r *Runner) run(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
	command := args[0]
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			command = a
			break
		}
	}
	cmd := exec.CommandContext(ctx, r.git, args...)
	cmd.Dir = dir
	cmd.Env = env
	stdout, stderr := &capped{limit: maxStdoutBytes}, &capped{limit: maxStderrBytes}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// Its own process group, so that git and what it starts can be signalled together.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if r.user != nil {
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: r.user.UID, Gid: r.user.GID}
	}
	// SIGTERM first, so that git can remove its lock files; killed after stopWait.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = stopWait

	start := time.Now()
	err := cmd.Run()
	if cmd.Process != nil {
		// Whatever is left of the group. ESRCH, nothing left, is the usual answer.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	r.log.Debug("git", "command", command, "took", time.Since(start), "error", err)
	if err != nil {
		exit := -1
		if ee, ok := errors.AsType[*exec.ExitError](err); ok {
			exit = ee.ExitCode()
		}
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		return nil, &Error{Command: command, Exit: exit, Stderr: stderr.buf.String(), Err: err}
	}
	return stdout.buf.Bytes(), nil
}
