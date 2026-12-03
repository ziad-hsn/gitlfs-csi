package gitproto

import (
	"errors"
	"fmt"
	"strings"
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
	// ErrNotOurRef matches a RemoteError in which the server says it does not have an object
	// the request asked for, such as the commit of a fetch.
	ErrNotOurRef = errors.New("the server does not have the requested object")
)

func protocolErrorf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrProtocol, fmt.Sprintf(format, args...))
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

// Is makes errors.Is(err, ErrNotOurRef) true for the message git's upload-pack sends for an
// object it does not have: "upload-pack: not our ref <id>".
func (e *RemoteError) Is(target error) bool {
	return target == ErrNotOurRef && strings.Contains(e.Message, "not our ref")
}
