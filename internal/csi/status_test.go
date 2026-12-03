package csi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"strings"
	"syscall"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ziad-hsn/gitlfs-csi/internal/gitproto"
	"github.com/ziad-hsn/gitlfs-csi/internal/lfs"
	"github.com/ziad-hsn/gitlfs-csi/internal/repository"
	"github.com/ziad-hsn/gitlfs-csi/internal/store"
	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// What a server or the network puts into an error in these tests. None of it may reach a
// message.
const (
	foreignHost    = "git.example.test"
	foreignAddress = "192.0.2.10"
	foreignURL     = "https://" + foreignHost + "/help/errors"
	foreignSecret  = "hunter2"
	// serverText stands for a response body or an ERR packet.
	serverText = "Access denied for " + foreignSecret + ". See " + foreignURL
)

func TestDescribe(t *testing.T) {
	const (
		commit = "0123456789abcdef0123456789abcdef01234567"
		oid    = "4d7a214614ab2935c943f9e0ff69d22eadbb8f32b1258daaa5e2ca24d17e2393"
	)
	git := func(err error) error { return &store.ServerError{Server: "Git", Err: err} }
	lfsErr := func(err error) error { return &store.ServerError{Server: "LFS", Err: err} }
	answered := func(op string, code int) error {
		return &transport.StatusError{Op: op, StatusCode: code, Status: fmt.Sprint(code, " from ", foreignHost), Challenge: `Basic realm="` + foreignHost + `"`, Message: serverText}
	}
	dial := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP(foreignAddress), Port: 443}, Err: syscall.ECONNREFUSED}

	tests := []struct {
		name string
		err  error
		code codes.Code
		// want is part of the message; exact means it is the whole message.
		want  string
		exact bool
	}{
		// The store and the repository reader.
		{"still fetching", fmt.Errorf("%w (commit %s): %w", store.ErrFetching, commit, context.DeadlineExceeded), codes.Aborted, "still being fetched", false},
		{"tree does not fit", fmt.Errorf("%w: the tree of commit %s needs 5 more bytes, 3 are free", store.ErrNoSpace, commit), codes.ResourceExhausted, "needs 5 more bytes", false},
		{"disk full during a download", lfsErr(fmt.Errorf("LFS object %s: %w", oid, &fs.PathError{Op: "write", Path: "/var/lib/store/tmp/objects/x.partial", Err: syscall.ENOSPC})), codes.ResourceExhausted, "is full", false},
		{"repository not found", fmt.Errorf("%w: %q", repository.ErrNotFound, "models"), codes.NotFound, `"models"`, false},
		{"repository misconfigured", fmt.Errorf("%w: %q: spec.git.credentialsSecretRef: the Secret driver/creds does not exist", repository.ErrMisconfigured, "models"), codes.FailedPrecondition, "driver/creds does not exist", false},
		{"API server does not answer", fmt.Errorf("%w: LFSRepository %q: %w", repository.ErrUnavailable, "models", &url.Error{Op: "Get", URL: "https://" + foreignAddress + ":6443/apis", Err: dial}), codes.Unavailable, "could not be read from the API server", false},

		// An answer the driver has decided on already.
		{"gRPC status", status.Error(codes.PermissionDenied, `LFSRepository "models" does not allow pods in namespace "other"`), codes.PermissionDenied, `LFSRepository "models" does not allow pods in namespace "other"`, true},

		// The Git server.
		{"commit unknown", git(fmt.Errorf("fetch: %w", &gitproto.RemoteError{Op: "fetch", Message: "upload-pack: not our ref " + commit})), codes.NotFound, "the Git server does not have the commit", true},
		{"other message of the Git server", git(&gitproto.RemoteError{Op: "fetch", Message: serverText}), codes.Internal, "the driver's log has the cause", false},
		{"credentials refused", git(answered("info/refs", 401)), codes.Unauthenticated, "HTTP 401 (Unauthorized) to the info/refs request", false},
		{"access forbidden", git(answered("info/refs", 403)), codes.PermissionDenied, "HTTP 403 (Forbidden)", false},
		{"repository unknown to the server", git(answered("info/refs", 404)), codes.NotFound, "HTTP 404 (Not Found) to the info/refs request", false},
		{"too many requests", git(answered("fetch", 429)), codes.Unavailable, "HTTP 429", false},
		{"server error", git(answered("fetch", 500)), codes.Unavailable, "HTTP 500", false},
		{"bad request", git(answered("fetch", 400)), codes.Internal, "HTTP 400", false},
		{"no protocol version 2", git(fmt.Errorf("%w: info/refs: first packet is data %q", gitproto.ErrProtocolV2Required, serverText)), codes.FailedPrecondition, "protocol version 2", false},
		{"submodule", git(fmt.Errorf("%w: %q is a submodule", gitproto.ErrUnsupported, "vendor/lib")), codes.FailedPrecondition, `"vendor/lib" is a submodule`, false},
		{"limit", git(fmt.Errorf("%w: more than %d entries", gitproto.ErrLimit, 10)), codes.FailedPrecondition, "more than 10 entries", false},
		{"Git protocol violation", git(fmt.Errorf("%w: fetch: unexpected %q", gitproto.ErrProtocol, serverText)), codes.Internal, "the Git server sent an answer the driver does not understand", true},
		{"Git server silent", git(fmt.Errorf("no response headers within 30s: %w", transport.ErrActivityTimeout)), codes.Unavailable, "the Git server stopped answering", true},
		{"Git server unreachable", git(fmt.Errorf("info/refs: %w", dial)), codes.Unavailable, "the Git server could not be reached", true},
		{"Git host unknown", git(&net.DNSError{Err: "no such host", Name: foreignHost, IsNotFound: true}), codes.Unavailable, "the Git server could not be reached", true},
		{"certificate not accepted", git(&tls.CertificateVerificationError{Err: x509.HostnameError{Host: foreignHost}}), codes.FailedPrecondition, "TLS certificate of the Git server", false},
		{"answer cut short", git(fmt.Errorf("%w: fetch: response ended early", io.ErrUnexpectedEOF)), codes.Unavailable, "ended early", false},
		{"driver stops", git(context.Canceled), codes.Unavailable, "interrupted", false},

		// The LFS server.
		{"object missing", lfsErr(&lfs.ObjectError{OID: oid, Code: 404, Message: serverText}), codes.NotFound, "does not have object " + oid, false},
		{"object removed", lfsErr(&lfs.ObjectError{OID: oid, Code: 410, Message: serverText}), codes.NotFound, "does not have object " + oid, false},
		{"object refused", lfsErr(&lfs.ObjectError{OID: oid, Code: 422, Message: serverText}), codes.Internal, "refused object " + oid + " with code 422", false},
		{"LFS credentials refused", lfsErr(answered("batch", 401)), codes.Unauthenticated, "the LFS server answered HTTP 401", false},
		{"LFS server down after retries", lfsErr(fmt.Errorf("LFS object %s: giving up after 8 attempts: %w", oid, answered("download "+oid, 503))), codes.Unavailable, "HTTP 503 (Service Unavailable) to the download " + oid + " request", false},
		{"LFS protocol violation", lfsErr(fmt.Errorf("%w: batch: %s", lfs.ErrProtocol, serverText)), codes.Internal, "the LFS server sent an answer the driver does not understand", true},
		{"content does not match", lfsErr(fmt.Errorf("LFS object %s: %w: object %s has sha256 %s", oid, lfs.ErrContentMismatch, oid, strings.Repeat("0", 64))), codes.Internal, "does not match its pointer", false},
		{"file error in the store", lfsErr(fmt.Errorf("LFS object %s: %w", oid, &fs.PathError{Op: "open", Path: "/var/lib/store/tmp/objects/x.partial", Err: syscall.EIO})), codes.Internal, "/var/lib/store/tmp/objects/x.partial", false},
		{"unknown error of a server exchange", lfsErr(errors.New(serverText)), codes.Internal, "fetching from the LFS server failed", false},

		// The node itself.
		{"mount refused", fmt.Errorf("binding /var/lib/store/trees/a/b to /var/lib/kubelet/pods/x/mount: %w", syscall.EPERM), codes.Internal, "binding /var/lib/store/trees/a/b to /var/lib/kubelet/pods/x/mount: operation not permitted", true},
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
			// The log gets the whole error, so the planted text must still be in it.
			if strings.Contains(tt.name, "server") && !strings.Contains(tt.err.Error(), "server") {
				t.Fatalf("the error does not name the server: %v", tt.err)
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
