package gitproto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

const (
	contentTypeAdvertisement = "application/x-git-upload-pack-advertisement"
	contentTypeRequest       = "application/x-git-upload-pack-request"
	contentTypeResult        = "application/x-git-upload-pack-result"

	maxCapabilityLines = 256
	maxAdvertisement   = 1 << 20
)

var (
	capKeyPattern   = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	capValuePattern = regexp.MustCompile(`^[A-Za-z0-9 _.,?\\/{}\[\]()<>!@#$%^&*+=:;-]+$`)
	objectIDPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	commandKeys     = map[string]struct{}{"ls-refs": {}, "fetch": {}, "object-info": {}, "bundle-uri": {}}
)

// Capabilities is a parsed protocol v2 capability advertisement.
type Capabilities struct {
	// Agent is the server's agent string, informational only.
	Agent string
	// ObjectFormat is the hash algorithm; "sha1" when the server does not advertise one.
	ObjectFormat string
	// Commands maps an advertised command to its feature list, e.g. "fetch" to
	// ["shallow", "wait-for-done", "filter"].
	Commands map[string][]string
	// Other holds the remaining capabilities (key to raw value, empty when none).
	Other map[string]string

	advertisedObjectFormat bool
}

// HasCommand reports whether the server advertised the command.
func (c *Capabilities) HasCommand(cmd string) bool { _, ok := c.Commands[cmd]; return ok }

// HasFeature reports whether the command advertised the feature.
func (c *Capabilities) HasFeature(cmd, feature string) bool {
	return slices.Contains(c.Commands[cmd], feature)
}

// Discover performs the info/refs request with "Git-Protocol: version=2" and parses the
// capability advertisement. A server that answers with anything but protocol v2, or that does not
// offer sha1 objects, is an error.
func (c *Client) Discover(ctx context.Context) (*Capabilities, error) {
	const op = "info/refs"
	body, err := c.do(ctx, op, http.MethodGet, "/info/refs?service=git-upload-pack", contentTypeAdvertisement, nil, nil)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	caps, err := parseAdvertisement(io.LimitReader(body, maxAdvertisement), op)
	if err != nil {
		return nil, err
	}
	return caps, nil
}

func parseAdvertisement(r io.Reader, op string) (*Capabilities, error) {
	pr := newPktReader(r)
	first, err := pr.next()
	if err != nil {
		return nil, eofAs(op, err)
	}
	if e := errPacket(op, first); e != nil {
		return nil, e
	}
	// Servers answer the smart HTTP request with "# service=git-upload-pack" and a flush before
	// the protocol payload; the protocol v2 text shows the payload alone. Both are valid.
	if first.kind == pktData && strings.HasPrefix(string(first.data), "# service=") {
		line, err := first.text()
		if err != nil {
			return nil, err
		}
		if line != "# service=git-upload-pack" {
			return nil, protocolErrorf("%s: unexpected service line %q", op, line)
		}
		fl, err := pr.next()
		if err != nil {
			return nil, eofAs(op, err)
		}
		if fl.kind != pktFlush {
			return nil, protocolErrorf("%s: service line must be followed by a flush packet, got %s", op, fl.kind)
		}
		if first, err = pr.next(); err != nil {
			return nil, eofAs(op, err)
		}
	}
	if first.kind != pktData || string(first.data) != "version 2\n" {
		// A v1 server starts with "version 1" or a ref line carrying capabilities behind a NUL.
		return nil, fmt.Errorf("%w: %s: first packet is %s %q, not \"version 2\"", ErrProtocolV2Required, op, first.kind, transport.Printable(first.data, 80))
	}

	caps := &Capabilities{ObjectFormat: "sha1", Commands: map[string][]string{}, Other: map[string]string{}}
	seen := map[string]struct{}{}
	for n := 0; ; n++ {
		if n >= maxCapabilityLines {
			return nil, protocolErrorf("%s: more than %d capability lines", op, maxCapabilityLines)
		}
		p, err := pr.next()
		if err != nil {
			return nil, eofAs(op, err)
		}
		if p.kind == pktFlush {
			break
		}
		line, err := p.text()
		if err != nil {
			return nil, err
		}
		key, value, hasValue := strings.Cut(line, "=")
		if !capKeyPattern.MatchString(key) {
			return nil, protocolErrorf("%s: invalid capability key %q", op, transport.Printable([]byte(key), 80))
		}
		if hasValue && !capValuePattern.MatchString(value) {
			return nil, protocolErrorf("%s: invalid value for capability %q", op, key)
		}
		if _, dup := seen[key]; dup {
			return nil, protocolErrorf("%s: capability %q advertised twice", op, key)
		}
		seen[key] = struct{}{}
		switch key {
		case "agent":
			caps.Agent = value
		case "object-format":
			if !hasValue {
				return nil, protocolErrorf("%s: object-format has no value", op)
			}
			caps.ObjectFormat, caps.advertisedObjectFormat = value, true
		default:
			if _, isCmd := commandKeys[key]; isCmd {
				caps.Commands[key] = strings.Fields(value)
			} else {
				caps.Other[key] = value
			}
		}
	}
	if err := pr.expectEnd(op); err != nil {
		return nil, err
	}
	if caps.ObjectFormat != "sha1" {
		return nil, fmt.Errorf("%w: server object-format is %q, only sha1 is supported", ErrUnsupported, caps.ObjectFormat)
	}
	return caps, nil
}

// eofAs turns a premature end of stream into a protocol error.
func eofAs(op string, err error) error {
	if errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %s: response ended early", io.ErrUnexpectedEOF, op)
	}
	return fmt.Errorf("%s: %w", op, err)
}

// commandRequest starts a command request: the command line, the object-format capability when the
// server advertised one, and the delimiter.
func commandRequest(caps *Capabilities, command string) (*pktBuilder, error) {
	if !caps.HasCommand(command) {
		return nil, fmt.Errorf("%w: server did not advertise the %s command", ErrUnsupported, command)
	}
	b := newPktBuilder()
	if err := b.line("command=" + command); err != nil {
		return nil, err
	}
	if caps.advertisedObjectFormat {
		if err := b.line("object-format=" + caps.ObjectFormat); err != nil {
			return nil, err
		}
	}
	if err := b.delim(); err != nil {
		return nil, err
	}
	return b, nil
}
