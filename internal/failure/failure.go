// Package failure says what went wrong with a clone or a lookup, in words that everyone who can
// see the pod or the claim may read.
package failure

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"syscall"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ziad-hsn/gitlfs-csi/internal/credentials"
	"github.com/ziad-hsn/gitlfs-csi/internal/git"
	"github.com/ziad-hsn/gitlfs-csi/internal/volumes"
)

// Describe returns the gRPC code for an error and the message that goes with it.
//
// The message ends up in events: the kubelet writes the answer to a publish call into the events
// of the pod, and the provisioner's error goes into the events of the claim. Everyone who can
// see the pod or the claim reads it there, so it is made of known parts only. What git printed,
// which can be text from a server, and the addresses that network errors name are left to the
// driver's log, which gets the whole error.
func Describe(err error) (codes.Code, string) {
	if st, ok := status.FromError(err); ok {
		return st.Code(), st.Message()
	}
	switch {
	case errors.Is(err, volumes.ErrCloning):
		return codes.Aborted, "the volume is still being cloned"
	case errors.Is(err, syscall.ENOSPC):
		return codes.ResourceExhausted, "the file system of the store is full"
	case errors.Is(err, credentials.ErrMisconfigured):
		// Names objects and keys, never values.
		return codes.FailedPrecondition, err.Error()
	case errors.Is(err, credentials.ErrUnavailable):
		return codes.Unavailable, "the ServiceAccount or a Secret it links to could not be read from the API server"
	case errors.Is(err, git.ErrInvalid):
		// Made of the volume's own attributes.
		return codes.InvalidArgument, err.Error()
	case errors.Is(err, git.ErrNoRef):
		return codes.NotFound, err.Error()
	case errors.Is(err, git.ErrNotOnBranch):
		return codes.FailedPrecondition, err.Error()
	}
	if ge, ok := errors.AsType[*git.Error](err); ok {
		return describeGit(ge)
	}
	if errors.Is(err, context.Canceled) {
		return codes.Unavailable, "the clone was interrupted"
	}
	// What is left happened on the node: its text names local paths at most.
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		return codes.Internal, pe.Error()
	}
	return codes.Internal, err.Error()
}

// describeGit handles a git command that failed, by what git's message says the cause is.
func describeGit(e *git.Error) (codes.Code, string) {
	switch e.Reason() {
	case git.ReasonCredential:
		return codes.Unauthenticated, "the server did not accept the credential, or asked for one and the Secrets of the ServiceAccount hold none for it"
	case git.ReasonNoRepository:
		return codes.NotFound, "the server has no repository at the URL, or does not show it to this credential"
	case git.ReasonNoCommit:
		return codes.NotFound, "the repository does not have the commit"
	case git.ReasonUnreachable:
		return codes.Unavailable, "the server could not be reached or stopped sending"
	case git.ReasonLFS:
		return codes.Internal, "git-lfs could not fetch a file that is stored in LFS; the driver's log has what it said"
	case git.ReasonForbidden:
		return codes.PermissionDenied, "the server answered HTTP 403: it refuses access to the repository, with the credential it got or without one"
	case git.ReasonServer:
		return codes.Unavailable, fmt.Sprintf("the server answered HTTP %d: it does not serve the request now", e.HTTPStatus())
	case git.ReasonCertificate:
		return codes.FailedPrecondition, "the TLS certificate of the server was not accepted"
	}
	if errors.Is(e.Err, context.Canceled) {
		return codes.Unavailable, "the clone was interrupted"
	}
	return codes.Internal, fmt.Sprintf("git %s failed; the driver's log has what it said", e.Command)
}
