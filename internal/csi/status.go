package csi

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

// describe returns the gRPC code for an error of a publish and the message that goes with it.
//
// The kubelet writes the message into the events of the pod, where everyone who can see the pod
// reads it. It is therefore made of known parts only. What git printed, which can be text from
// a server, and the addresses that network errors name are left to the driver's log, which gets
// the whole error.
func describe(err error) (codes.Code, string) {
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
		return codes.Unavailable, "the pod's ServiceAccount or a Secret it links to could not be read from the API server"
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
		return codes.Unauthenticated, "the server did not accept the credential, or asked for one and the Secrets of the pod's ServiceAccount hold none for it"
	case git.ReasonNoRepository:
		return codes.NotFound, "the server has no repository at the URL, or does not show it to this credential"
	case git.ReasonNoCommit:
		return codes.NotFound, "the repository does not have the commit"
	case git.ReasonUnreachable:
		return codes.Unavailable, "the server could not be reached or stopped sending"
	case git.ReasonLFS:
		return codes.Internal, "git-lfs could not fetch a file that is stored in LFS; the driver's log has what it said"
	}
	if errors.Is(e.Err, context.Canceled) {
		return codes.Unavailable, "the clone was interrupted"
	}
	return codes.Internal, fmt.Sprintf("git %s failed; the driver's log has what it said", e.Command)
}

// volumeStays reports whether the kubelet goes on treating a volume as possibly published after
// NodePublishVolume answered with code. After these codes it calls NodeUnpublishVolume before it
// forgets the volume; after any other error it forgets the volume at once and calls nothing.
func volumeStays(code codes.Code) bool {
	switch code {
	case codes.Canceled, codes.DeadlineExceeded, codes.Unavailable, codes.ResourceExhausted, codes.Aborted:
		return true
	}
	return false
}
