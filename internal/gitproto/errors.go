package gitproto

import (
	"errors"
	"fmt"
)

var (
	// ErrProtocolV2Required is returned when the server answers without protocol version 2.
	// There is no fallback to version 1.
	ErrProtocolV2Required = errors.New("server does not speak git protocol v2")
	// ErrProtocol is wrapped by every error caused by data that violates the wire protocol.
	ErrProtocol = errors.New("git protocol violation")
	// ErrUnsupported is wrapped by errors for valid data this client refuses (submodules,
	// unsupported modes, unsupported object formats).
	ErrUnsupported = errors.New("unsupported by this client")
	// ErrLimit is wrapped by errors for data that exceeds a configured size limit.
	ErrLimit = errors.New("size limit exceeded")
)

func protocolErrorf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrProtocol, fmt.Sprintf(format, args...))
}

// HTTPError is a non-200 answer from the server.
type HTTPError struct {
	// Op names the request ("info/refs", "ls-refs", "fetch").
	Op string
	// StatusCode is the HTTP status code.
	StatusCode int
	// Status is the HTTP status line text.
	Status string
	// Challenge is the WWW-Authenticate header of a 401 answer, if any.
	Challenge string
	// Body is the start of the response body, printable characters only.
	Body string
}

func (e *HTTPError) Error() string {
	s := fmt.Sprintf("%s: server answered %s", e.Op, e.Status)
	if e.Challenge != "" {
		s += fmt.Sprintf(" (WWW-Authenticate: %s)", e.Challenge)
	}
	if e.Body != "" {
		s += ": " + e.Body
	}
	return s
}

// RemoteError is an error message sent by the server inside the protocol stream ("ERR ..." or
// side-band channel 3).
type RemoteError struct {
	Op      string
	Message string
}

func (e *RemoteError) Error() string {
	return fmt.Sprintf("%s: server reported: %s", e.Op, e.Message)
}
