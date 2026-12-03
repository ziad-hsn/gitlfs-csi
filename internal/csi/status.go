package csi

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"syscall"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ziad-hsn/gitlfs-csi/internal/gitproto"
	"github.com/ziad-hsn/gitlfs-csi/internal/lfs"
	"github.com/ziad-hsn/gitlfs-csi/internal/repository"
	"github.com/ziad-hsn/gitlfs-csi/internal/store"
	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// describe returns the gRPC code for an error of a publish and the message that goes with it.
//
// The kubelet writes the message into the events of the pod, where everyone who can see the pod
// reads it. It is therefore made of known parts only. What a server sent, and the addresses that
// network errors name, are left to the driver's log, which gets the whole error.
func describe(err error) (codes.Code, string) {
	if st, ok := status.FromError(err); ok {
		return st.Code(), st.Message()
	}
	switch {
	case errors.Is(err, store.ErrFetching):
		return codes.Aborted, "the commit is still being fetched"
	case errors.Is(err, store.ErrNoSpace):
		return codes.ResourceExhausted, err.Error()
	case errors.Is(err, syscall.ENOSPC):
		return codes.ResourceExhausted, "the file system of the store is full"
	case errors.Is(err, repository.ErrNotFound):
		return codes.NotFound, err.Error()
	case errors.Is(err, repository.ErrMisconfigured):
		return codes.FailedPrecondition, err.Error()
	case errors.Is(err, repository.ErrUnavailable):
		return codes.Unavailable, "the LFSRepository or a Secret it names could not be read from the API server"
	}
	if se, ok := errors.AsType[*store.ServerError](err); ok {
		return describeServer(se.Server, se.Err)
	}
	// What is left happened on the node: its text names local paths at most.
	return codes.Internal, err.Error()
}

// describeServer handles an error from an exchange with the Git or the LFS server.
func describeServer(server string, err error) (codes.Code, string) {
	if oe, ok := errors.AsType[*lfs.ObjectError](err); ok {
		if oe.Code == http.StatusNotFound || oe.Code == http.StatusGone {
			return codes.NotFound, fmt.Sprintf("the LFS server does not have object %s (code %d)", oe.OID, oe.Code)
		}
		return codes.Internal, fmt.Sprintf("the LFS server refused object %s with code %d", oe.OID, oe.Code)
	}
	if se, ok := errors.AsType[*transport.StatusError](err); ok {
		return describeHTTP(server, se)
	}
	switch {
	case errors.Is(err, gitproto.ErrNotOurRef):
		return codes.NotFound, "the Git server does not have the commit"
	case errors.Is(err, gitproto.ErrProtocolV2Required):
		return codes.FailedPrecondition, "the Git server does not speak Git protocol version 2"
	case errors.Is(err, gitproto.ErrUnsupported), errors.Is(err, gitproto.ErrLimit):
		// These describe the repository's content in the driver's own words.
		return codes.FailedPrecondition, err.Error()
	case errors.Is(err, lfs.ErrContentMismatch):
		return codes.Internal, err.Error()
	case errors.Is(err, gitproto.ErrProtocol), errors.Is(err, lfs.ErrProtocol):
		return codes.Internal, fmt.Sprintf("the %s server sent an answer the driver does not understand", server)
	case errors.Is(err, transport.ErrActivityTimeout):
		return codes.Unavailable, fmt.Sprintf("the %s server stopped answering", server)
	case errors.Is(err, context.Canceled):
		return codes.Unavailable, "the fetch was interrupted"
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return codes.Unavailable, fmt.Sprintf("the connection to the %s server ended early", server)
	}
	// A failed file operation is checked before the network errors: the system error inside it
	// counts as one of those too.
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		return codes.Internal, pe.Error()
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return codes.FailedPrecondition, fmt.Sprintf("the TLS certificate of the %s server was not accepted", server)
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return codes.Unavailable, fmt.Sprintf("the %s server could not be reached", server)
	}
	return codes.Internal, fmt.Sprintf("fetching from the %s server failed; the driver's log has the cause", server)
}

// describeHTTP handles an HTTP status the Git or the LFS server answered with. The name of the
// request comes from the driver; the response's own text is not used.
func describeHTTP(server string, e *transport.StatusError) (codes.Code, string) {
	answer := fmt.Sprintf("the %s server answered HTTP %d (%s) to the %s request", server, e.StatusCode, http.StatusText(e.StatusCode), e.Op)
	switch c := e.StatusCode; {
	case c == http.StatusUnauthorized:
		return codes.Unauthenticated, answer + ": it did not accept the credentials of the LFSRepository"
	case c == http.StatusForbidden:
		return codes.PermissionDenied, answer + ": the credentials of the LFSRepository do not give access"
	case c == http.StatusNotFound || c == http.StatusGone:
		return codes.NotFound, answer
	case c == http.StatusRequestTimeout || c == http.StatusTooManyRequests || c >= 500:
		return codes.Unavailable, answer
	}
	return codes.Internal, answer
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
