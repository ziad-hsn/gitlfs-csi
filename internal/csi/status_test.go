package csi

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"strings"
	"syscall"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ziad-hsn/gitlfs-csi/internal/credentials"
	"github.com/ziad-hsn/gitlfs-csi/internal/git"
	"github.com/ziad-hsn/gitlfs-csi/internal/volumes"
)

// What a server or the network puts into an error in these tests. None of it may reach a
// message.
const (
	foreignHost    = "git.example.test"
	foreignAddress = "192.0.2.10"
	foreignURL     = "https://" + foreignHost + "/help/errors"
	foreignSecret  = "hunter2"
	// serverText stands for what a server sends and git prints after "remote:".
	serverText = "Access denied for " + foreignSecret + ". See " + foreignURL
)

func TestDescribe(t *testing.T) {
	const commit = "0123456789abcdef0123456789abcdef01234567"
	// failed is a git command that ended with git's usual status and the given last line, after
	// text from the server.
	failed := func(command, last string) error {
		return &git.Error{Command: command, Exit: 128, Stderr: "remote: " + serverText + "\n" + last + "\n", Err: errors.New("exit status 128")}
	}
	repository := "'https://" + foreignHost + "/team/repo.git/'"
	dial := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP(foreignAddress), Port: 6443}, Err: syscall.ECONNREFUSED}

	tests := []struct {
		name string
		err  error
		code codes.Code
		// want is part of the message; exact means it is the whole message.
		want  string
		exact bool
	}{
		// The store of volumes and the reader of credentials.
		{"still cloning", fmt.Errorf("%w: %w", volumes.ErrCloning, context.DeadlineExceeded), codes.Aborted, "the volume is still being cloned", true},
		{"disk full", fmt.Errorf("volumes: %w", &fs.PathError{Op: "mkdir", Path: "/var/lib/store/tmp/x", Err: syscall.ENOSPC}), codes.ResourceExhausted, "the file system of the store is full", true},
		{"ServiceAccount missing", fmt.Errorf("%w: ServiceAccount team/builder does not exist", credentials.ErrMisconfigured), codes.FailedPrecondition, "team/builder does not exist", false},
		{"Secret unusable", fmt.Errorf("%w: Secret team/git needs both keys %q and %q", credentials.ErrMisconfigured, "username", "password"), codes.FailedPrecondition, `team/git needs both keys "username" and "password"`, false},
		{"API server does not answer", fmt.Errorf("%w: ServiceAccount team/builder: %w", credentials.ErrUnavailable, &url.Error{Op: "Get", URL: "https://" + foreignAddress + ":6443/api", Err: dial}), codes.Unavailable, "could not be read from the API server", false},

		// An answer the driver has decided on already.
		{"gRPC status", status.Error(codes.InvalidArgument, "volume id is required"), codes.InvalidArgument, "volume id is required", true},

		// What the volume asks for.
		{"values git is not given", fmt.Errorf("%w: a tag cannot be combined with a commit or a branch", git.ErrInvalid), codes.InvalidArgument, "a tag cannot be combined", false},
		{"no such branch", fmt.Errorf("%w: refs/heads/release", git.ErrNoRef), codes.NotFound, "no such branch or tag: refs/heads/release", false},
		{"commit not on the branch", fmt.Errorf("%w: commit %s, branch %q", git.ErrNotOnBranch, commit, "main"), codes.FailedPrecondition, "the commit is not on the branch", false},

		// What git says about the server.
		{"server refuses the credential", failed("fetch", "fatal: Authentication failed for "+repository), codes.Unauthenticated, "the server did not accept the credential", false},
		{"server wants a credential", failed("fetch", "fatal: could not read Username for 'https://"+foreignHost+"': terminal prompts disabled"), codes.Unauthenticated, "the Secrets of the pod's ServiceAccount hold none for it", false},
		{"server has no such repository", failed("ls-remote", "fatal: repository "+repository+" not found"), codes.NotFound, "the server has no repository at the URL", false},
		{"server has no such commit", failed("fetch", "fatal: remote error: upload-pack: not our ref "+commit), codes.NotFound, "the repository does not have the commit", true},
		{"server cannot be found", failed("fetch", "fatal: unable to access "+repository+": Could not resolve host: "+foreignHost), codes.Unavailable, "the server could not be reached or stopped sending", true},
		{"server refuses the connection", failed("fetch", "fatal: unable to access "+repository+": Failed to connect to "+foreignAddress+" port 443 after 0 ms: Could not connect to server"), codes.Unavailable, "the server could not be reached or stopped sending", true},
		{"server goes silent", failed("fetch", "fatal: unable to access "+repository+": Operation too slow. Less than 1 bytes/sec transferred the last 300 seconds"), codes.Unavailable, "the server could not be reached or stopped sending", true},
		{"LFS server fails", failed("checkout", "Error downloading object: data/large.bin (539ae72): Smudge error: batch response: "+serverText+"\nerror: external filter 'git-lfs filter-process' failed"), codes.Internal, "git-lfs could not fetch a file that is stored in LFS", false},
		{"other words of the server", failed("fetch", "fatal: "+serverText), codes.Internal, "git fetch failed; the driver's log has what it said", true},
		{"driver stops", &git.Error{Command: "fetch", Exit: -1, Stderr: serverText, Err: context.Canceled}, codes.Unavailable, "the clone was interrupted", true},
		{"volume goes while its clone waits", context.Canceled, codes.Unavailable, "the clone was interrupted", true},

		// The node itself.
		{"mount refused", fmt.Errorf("binding /var/lib/store/volumes/a/tree to /var/lib/kubelet/pods/x/mount: %w", syscall.EPERM), codes.Internal, "binding /var/lib/store/volumes/a/tree to /var/lib/kubelet/pods/x/mount", false},
		{"file error in the store", fmt.Errorf("volumes: %w", &fs.PathError{Op: "rename", Path: "/var/lib/store/tmp/x/volume", Err: syscall.EIO}), codes.Internal, "/var/lib/store/tmp/x/volume", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, message := describe(tt.err)
			if code != tt.code || !strings.Contains(message, tt.want) || (tt.exact && message != tt.want) {
				t.Fatalf("got %s %q, want %s with %q", code, message, tt.code, tt.want)
			}
			for _, foreign := range []string{foreignHost, foreignAddress, foreignSecret, "://"} {
				if strings.Contains(message, foreign) {
					t.Fatalf("the message contains %q: %q", foreign, message)
				}
			}
			// The log gets the whole error, so what the server or the network said must still be in it.
			if whole := tt.err.Error(); strings.Contains(tt.name, "server") && !strings.Contains(whole, foreignHost) && !strings.Contains(whole, foreignAddress) {
				t.Fatalf("the error has lost what the server said: %v", tt.err)
			}
		})
	}
}

// The codes after which the kubelet calls NodeUnpublishVolume are the ones it does not treat as
// final: see isFinalError in the kubelet's CSI client.
func TestVolumeStays(t *testing.T) {
	stays := map[codes.Code]bool{
		codes.Canceled: true, codes.DeadlineExceeded: true, codes.Unavailable: true, codes.ResourceExhausted: true, codes.Aborted: true,
	}
	for code := codes.OK + 1; code <= codes.Unauthenticated; code++ {
		if got := volumeStays(code); got != stays[code] {
			t.Errorf("%s: volumeStays is %v, want %v", code, got, stays[code])
		}
	}
}
