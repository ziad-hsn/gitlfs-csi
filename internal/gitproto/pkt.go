package gitproto

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/git-lfs/pktline"

	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// Section terminators of the pkt-line stream.
type pktKind int

const (
	pktData  pktKind = iota // a data packet
	pktFlush                // 0000
	pktDelim                // 0001
)

type pkt struct {
	kind pktKind
	data []byte // payload of a data packet, without the length header
}

// pktReader reads packets strictly. It adds to the pktline library what the library leaves open:
// a short payload at end of stream is an error (the library returns the partial payload without
// one), the 65516-byte payload limit is enforced, and response-end packets are rejected.
type pktReader struct {
	br *bufio.Reader
	pl *pktline.Pktline
}

func newPktReader(r io.Reader) *pktReader {
	br := bufio.NewReaderSize(r, 64*1024)
	// pktline.NewPktline wraps its reader in bufio.NewReader, which returns br unchanged because
	// br is already a large enough *bufio.Reader; that keeps br usable for end-of-stream checks.
	return &pktReader{br: br, pl: pktline.NewPktline(br, nil)}
}

// next returns the next packet. It returns io.EOF only when the stream ends exactly between two
// packets; a stream cut inside a packet is io.ErrUnexpectedEOF.
func (r *pktReader) next() (pkt, error) {
	payload, length, err := r.pl.ReadPacketWithLength()
	if err != nil {
		switch {
		case errors.Is(err, io.EOF):
			return pkt{}, io.EOF
		case errors.Is(err, io.ErrUnexpectedEOF):
			return pkt{}, fmt.Errorf("%w: stream ended inside a packet header", io.ErrUnexpectedEOF)
		// The library reports the reserved lengths 2 and 3 only through this text.
		// TestPktReader fails if the text changes.
		case strings.Contains(err.Error(), "Invalid packet length"):
			return pkt{}, protocolErrorf("invalid packet length (response-end or reserved packets are not expected over HTTP)")
		default:
			if _, ok := errors.AsType[*strconv.NumError](err); ok {
				return pkt{}, protocolErrorf("malformed packet header: %v", err)
			}
			// Anything else is a read error from the connection and keeps its type.
			return pkt{}, err
		}
	}
	switch length {
	case 0:
		return pkt{kind: pktFlush}, nil
	case 1:
		return pkt{kind: pktDelim}, nil
	}
	// The library's MaxPacketLength (65516) is the payload limit; the whole packet is 65520 bytes.
	if length-4 > pktline.MaxPacketLength {
		return pkt{}, protocolErrorf("packet of %d bytes exceeds the maximum of %d", length, pktline.MaxPacketLength+4)
	}
	if len(payload) != length-4 {
		return pkt{}, fmt.Errorf("%w: stream ended inside a packet (%d of %d payload bytes)", io.ErrUnexpectedEOF, len(payload), length-4)
	}
	return pkt{kind: pktData, data: payload}, nil
}

// text returns the payload of a data packet as a line: it must end in exactly one LF and contain
// no NUL or further LF.
func (p pkt) text() (string, error) {
	if p.kind != pktData {
		return "", protocolErrorf("expected a text packet, got %s", p.kind)
	}
	s, ok := strings.CutSuffix(string(p.data), "\n")
	if !ok {
		return "", protocolErrorf("text packet %q has no trailing newline", transport.Printable(p.data, 80))
	}
	if strings.ContainsAny(s, "\x00\n") {
		return "", protocolErrorf("text packet %q contains NUL or LF", transport.Printable(p.data, 80))
	}
	return s, nil
}

// textOptionalLF is text for lines that real servers send without the LF the protocol text shows
// (git sends the lines of the shallow-info section as "shallow <oid>" with no LF). One trailing
// LF is accepted but not required.
func (p pkt) textOptionalLF() (string, error) {
	if p.kind != pktData {
		return "", protocolErrorf("expected a text packet, got %s", p.kind)
	}
	s := strings.TrimSuffix(string(p.data), "\n")
	if strings.ContainsAny(s, "\x00\n") {
		return "", protocolErrorf("text packet %q contains NUL or LF", transport.Printable(p.data, 80))
	}
	return s, nil
}

func (k pktKind) String() string {
	switch k {
	case pktData:
		return "data packet"
	case pktFlush:
		return "flush packet"
	case pktDelim:
		return "delim packet"
	}
	return "unknown packet"
}

// expectEnd verifies that nothing follows the final flush packet.
func (r *pktReader) expectEnd(op string) error {
	if _, err := r.br.Peek(1); err == nil {
		return protocolErrorf("%s: unexpected data after the final flush packet", op)
	} else if !errors.Is(err, io.EOF) {
		return fmt.Errorf("%s: %w", op, err)
	}
	return nil
}

// errPacket recognises a server "ERR <message>" packet.
func errPacket(op string, p pkt) error {
	if p.kind != pktData || !bytes.HasPrefix(p.data, []byte("ERR ")) {
		return nil
	}
	return &RemoteError{Op: op, Message: transport.Printable(bytes.TrimPrefix(p.data, []byte("ERR ")), 512)}
}

// pktBuilder builds a request body.
type pktBuilder struct {
	buf bytes.Buffer
	pl  *pktline.Pktline
}

func newPktBuilder() *pktBuilder {
	b := &pktBuilder{}
	b.pl = pktline.NewPktline(nil, &b.buf)
	return b
}

func (b *pktBuilder) line(s string) error { return b.pl.WritePacketText(s) }
func (b *pktBuilder) delim() error        { return b.pl.WriteDelim() }
func (b *pktBuilder) flush() error        { return b.pl.WriteFlush() }
func (b *pktBuilder) bytes() []byte       { return b.buf.Bytes() }
