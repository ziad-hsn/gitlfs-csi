package csi

import (
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ziad-hsn/gitlfs-csi/internal/repository"
	"github.com/ziad-hsn/gitlfs-csi/internal/store"
)

// statusOf returns the gRPC status the kubelet gets for an error of a publish.
func statusOf(err error) *status.Status {
	if st, ok := status.FromError(err); ok {
		return st
	}
	return status.New(codeOf(err), err.Error())
}

func codeOf(err error) codes.Code {
	switch {
	case errors.Is(err, store.ErrFetching):
		return codes.Aborted
	case errors.Is(err, store.ErrNoSpace):
		return codes.ResourceExhausted
	case errors.Is(err, repository.ErrNotFound):
		return codes.NotFound
	case errors.Is(err, repository.ErrMisconfigured):
		return codes.FailedPrecondition
	}
	return codes.Internal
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
