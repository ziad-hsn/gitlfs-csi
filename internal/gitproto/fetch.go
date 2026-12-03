package gitproto

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// FetchResponse is the answer to a fetch of one commit with depth 1.
type FetchResponse struct {
	// Shallow lists the commits whose parents are not in the pack. For a commit with parents it is
	// exactly the wanted commit; for a root commit it is empty.
	Shallow []string
	// Pack streams the pack file, demultiplexed from the side-band. Reading it to io.EOF means the
	// server finished the stream; an error on side-band channel 3 or a truncated stream is an
	// error. Close it.
	Pack io.ReadCloser
}

// Fetch requests the commit with "want <commit>", "deepen 1", "no-progress" and "done". The
// server may serve any commit it can reach; whether it does is decided by its configuration.
func (c *Client) Fetch(ctx context.Context, caps *Capabilities, commit string) (*FetchResponse, error) {
	const op = "fetch"
	if !objectIDPattern.MatchString(commit) {
		return nil, fmt.Errorf("%s: %q is not a 40-hex commit id", op, commit)
	}
	if !caps.HasCommand("fetch") {
		return nil, fmt.Errorf("%w: server did not advertise the fetch command", ErrUnsupported)
	}
	if !caps.HasFeature("fetch", "shallow") {
		return nil, fmt.Errorf("%w: server does not advertise fetch=shallow, needed for depth 1", ErrUnsupported)
	}
	b, err := commandRequest(caps, "fetch")
	if err == nil {
		for _, l := range []string{"no-progress", "ofs-delta", "want " + commit, "deepen 1", "done"} {
			if err = b.line(l); err != nil {
				break
			}
		}
	}
	if err == nil {
		err = b.flush()
	}
	if err != nil {
		return nil, fmt.Errorf("%s: building request: %w", op, err)
	}
	body, err := c.do(ctx, op, http.MethodPost, "/git-upload-pack", contentTypeResult,
		http.Header{"Content-Type": {contentTypeRequest}, "Accept": {contentTypeResult}}, b.bytes())
	if err != nil {
		return nil, err
	}
	fr, err := parseFetchResponse(body, commit)
	if err != nil {
		body.Close()
		return nil, err
	}
	return fr, nil
}

// parseFetchResponse reads the sections up to the start of the packfile. With "done" sent the
// grammar allows only [shallow-info delim] packfile flush. Any other section, including
// acknowledgments, wanted-refs and packfile-uris that were never requested, is an error.
func parseFetchResponse(body io.ReadCloser, commit string) (*FetchResponse, error) {
	const op = "fetch"
	pr := newPktReader(body)
	fr := &FetchResponse{}
	seenShallow := false
	for {
		p, err := pr.next()
		if err != nil {
			return nil, eofAs(op, err)
		}
		if e := errPacket(op, p); e != nil {
			return nil, e
		}
		if p.kind != pktData {
			return nil, protocolErrorf("%s: expected a section header, got %s", op, p.kind)
		}
		header, err := p.text()
		if err != nil {
			return nil, err
		}
		switch header {
		case "shallow-info":
			if seenShallow {
				return nil, protocolErrorf("%s: shallow-info section sent twice", op)
			}
			seenShallow = true
			if fr.Shallow, err = readShallowInfo(pr, commit); err != nil {
				return nil, err
			}
		case "packfile":
			fr.Pack = &packReader{pr: pr, body: body}
			return fr, nil
		default:
			return nil, protocolErrorf("%s: unexpected section %q (a request with done and deepen 1 allows only shallow-info and packfile)", op, transport.Printable([]byte(header), 40))
		}
	}
}

func readShallowInfo(pr *pktReader, commit string) ([]string, error) {
	const op = "fetch shallow-info"
	var shallow []string
	for {
		p, err := pr.next()
		if err != nil {
			return nil, eofAs(op, err)
		}
		if p.kind == pktDelim {
			return shallow, nil
		}
		if p.kind != pktData {
			return nil, protocolErrorf("%s: section must end with a delim packet, got %s", op, p.kind)
		}
		line, err := p.textOptionalLF()
		if err != nil {
			return nil, err
		}
		verb, id, _ := strings.Cut(line, " ")
		switch verb {
		case "shallow":
			if !objectIDPattern.MatchString(id) {
				return nil, protocolErrorf("%s: %q is not a 40-hex object id", op, transport.Printable([]byte(id), 48))
			}
			if id != commit {
				return nil, protocolErrorf("%s: server marked %s shallow, but only the wanted commit %s can be at depth 1", op, id, commit)
			}
			shallow = append(shallow, id)
		case "unshallow":
			return nil, protocolErrorf("%s: unshallow %q sent, but no shallow commits were declared", op, transport.Printable([]byte(id), 48))
		default:
			return nil, protocolErrorf("%s: unexpected line %q", op, transport.Printable([]byte(line), 80))
		}
	}
}

// packReader demultiplexes the side-band of the packfile section.
type packReader struct {
	pr   *pktReader
	body io.Closer
	buf  []byte
	done bool
	err  error
}

const (
	bandData     = 1
	bandProgress = 2
	bandFatal    = 3
)

func (r *packReader) Read(p []byte) (int, error) {
	const op = "fetch packfile"
	for len(r.buf) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		if r.done {
			return 0, io.EOF
		}
		pk, err := r.pr.next()
		if err != nil {
			r.err = eofAs(op, err)
			return 0, r.err
		}
		switch pk.kind {
		case pktFlush:
			if err := r.pr.expectEnd(op); err != nil {
				r.err = err
				return 0, err
			}
			r.done = true
			return 0, io.EOF
		case pktDelim:
			r.err = protocolErrorf("%s: delim packet inside the packfile section", op)
			return 0, r.err
		}
		if len(pk.data) == 0 {
			r.err = protocolErrorf("%s: packet without a side-band byte", op)
			return 0, r.err
		}
		switch pk.data[0] {
		case bandData:
			r.buf = pk.data[1:]
		case bandProgress:
			// Progress text is informational; "no-progress" was requested, so little arrives.
		case bandFatal:
			r.err = &RemoteError{Op: op, Message: transport.Printable(pk.data[1:], 512)}
			return 0, r.err
		default:
			r.err = protocolErrorf("%s: unknown side-band channel %d", op, pk.data[0])
			return 0, r.err
		}
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (r *packReader) Close() error { return r.body.Close() }
