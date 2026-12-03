package gitproto

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// Ref is one reference reported by ls-refs.
type Ref struct {
	Name string
	// ID is the object the reference points to (40 hex).
	ID string
	// SymrefTarget is set for symbolic references when symrefs were requested.
	SymrefTarget string
	// Peeled is the object an annotated tag points to, when peel was requested.
	Peeled string
}

// LsRefsOptions selects what ls-refs reports.
type LsRefsOptions struct {
	// Prefixes limits the output to references with one of these prefixes.
	Prefixes []string
	Peel     bool
	Symrefs  bool
}

const maxRefs = 100000

// LsRefs lists references. Its result tells which refs point at a revision; it is not used to
// choose one.
func (c *Client) LsRefs(ctx context.Context, caps *Capabilities, opts LsRefsOptions) ([]Ref, error) {
	const op = "ls-refs"
	b, err := commandRequest(caps, "ls-refs")
	if err != nil {
		return nil, err
	}
	if opts.Symrefs {
		err = b.line("symrefs")
	}
	if err == nil && opts.Peel {
		err = b.line("peel")
	}
	for _, p := range opts.Prefixes {
		if err != nil {
			break
		}
		if p == "" || strings.ContainsAny(p, "\x00\n") {
			return nil, fmt.Errorf("%s: invalid ref prefix %q", op, p)
		}
		err = b.line("ref-prefix " + p)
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
	defer body.Close()

	pr := newPktReader(body)
	var refs []Ref
	for {
		p, err := pr.next()
		if err != nil {
			return nil, eofAs(op, err)
		}
		if e := errPacket(op, p); e != nil {
			return nil, e
		}
		if p.kind == pktFlush {
			break
		}
		line, err := p.text()
		if err != nil {
			return nil, err
		}
		if len(refs) >= maxRefs {
			return nil, protocolErrorf("%s: more than %d refs", op, maxRefs)
		}
		ref, err := parseRefLine(op, line)
		if err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	if err := pr.expectEnd(op); err != nil {
		return nil, err
	}
	return refs, nil
}

func parseRefLine(op, line string) (Ref, error) {
	fields := strings.Split(line, " ")
	if len(fields) < 2 {
		return Ref{}, protocolErrorf("%s: ref line %q has no ref name", op, transport.Printable([]byte(line), 80))
	}
	if !objectIDPattern.MatchString(fields[0]) {
		return Ref{}, protocolErrorf("%s: ref line %q: %q is not a 40-hex object id", op, transport.Printable([]byte(line), 80), transport.Printable([]byte(fields[0]), 48))
	}
	r := Ref{ID: fields[0], Name: fields[1]}
	if r.Name == "" || strings.ContainsAny(r.Name, "\x00") {
		return Ref{}, protocolErrorf("%s: invalid ref name in %q", op, transport.Printable([]byte(line), 80))
	}
	for _, attr := range fields[2:] {
		switch k, v, _ := strings.Cut(attr, ":"); k {
		case "symref-target":
			if v == "" {
				return Ref{}, protocolErrorf("%s: empty symref-target for %s", op, r.Name)
			}
			r.SymrefTarget = v
		case "peeled":
			if !objectIDPattern.MatchString(v) {
				return Ref{}, protocolErrorf("%s: peeled value for %s is not a 40-hex object id", op, r.Name)
			}
			r.Peeled = v
		default:
			return Ref{}, protocolErrorf("%s: unknown ref attribute %q on %s", op, transport.Printable([]byte(attr), 40), r.Name)
		}
	}
	return r, nil
}
