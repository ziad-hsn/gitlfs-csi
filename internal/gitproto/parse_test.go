package gitproto

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// pk frames a text line; the pure-parsing tests below build byte streams with it.
func pk(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

const (
	flush = "0000"
	delim = "0001"
)

func TestPktReader(t *testing.T) {
	t.Run("data flush delim then EOF", func(t *testing.T) {
		r := newPktReader(strings.NewReader(pk("hi\n") + flush + delim))
		for i, want := range []pktKind{pktData, pktFlush, pktDelim} {
			p, err := r.next()
			if err != nil || p.kind != want {
				t.Fatalf("packet %d: %v %v", i, p.kind, err)
			}
		}
		if _, err := r.next(); !errors.Is(err, io.EOF) {
			t.Fatalf("want io.EOF, got %v", err)
		}
	})
	tests := []struct {
		name  string
		in    string
		want  error  // errors.Is target
		match string // or substring
	}{
		{"non-hex length", "zzzzabc", ErrProtocol, "malformed packet header"},
		{"response-end packet", "0002", ErrProtocol, "invalid packet length"},
		{"length 3", "0003", ErrProtocol, "invalid packet length"},
		{"header cut", "00", io.ErrUnexpectedEOF, ""},
		{"payload cut", "0010abc", io.ErrUnexpectedEOF, "inside a packet"},
		{"payload missing", "0008", io.ErrUnexpectedEOF, "inside a packet"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := newPktReader(strings.NewReader(tt.in)).next()
			if err == nil || !errors.Is(err, tt.want) || !strings.Contains(err.Error(), tt.match) {
				t.Fatalf("got %v", err)
			}
		})
	}
	t.Run("oversize packet", func(t *testing.T) {
		_, err := newPktReader(strings.NewReader("fff1" + strings.Repeat("a", 0xfff1-4))).next()
		if !errors.Is(err, ErrProtocol) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("maximum size packet is accepted", func(t *testing.T) {
		p, err := newPktReader(strings.NewReader("fff0" + strings.Repeat("a", 0xfff0-4))).next()
		if err != nil || len(p.data) != 65516 {
			t.Fatalf("got %d bytes, %v", len(p.data), err)
		}
	})
	t.Run("text rules", func(t *testing.T) {
		for _, in := range []string{pk("no newline"), pk("a\x00b\n"), pk("a\nb\n"), flush} {
			p, err := newPktReader(strings.NewReader(in)).next()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := p.text(); !errors.Is(err, ErrProtocol) {
				t.Errorf("%q: want protocol error, got %v", in, err)
			}
		}
	})
	t.Run("expectEnd", func(t *testing.T) {
		r := newPktReader(strings.NewReader(flush + "x"))
		if _, err := r.next(); err != nil {
			t.Fatal(err)
		}
		if err := r.expectEnd("t"); !errors.Is(err, ErrProtocol) {
			t.Fatalf("got %v", err)
		}
	})
}

func advert(lines ...string) string {
	var sb strings.Builder
	for _, l := range lines {
		sb.WriteString(pk(l))
	}
	return sb.String()
}

func TestParseAdvertisement(t *testing.T) {
	good := advert("version 2\n", "agent=git/2.48.1\n", "ls-refs=unborn\n", "fetch=shallow wait-for-done filter\n", "server-option\n", "object-format=sha1\n") + flush
	t.Run("with service header", func(t *testing.T) {
		caps, err := parseAdvertisement(strings.NewReader(pk("# service=git-upload-pack\n")+flush+good), "t")
		if err != nil {
			t.Fatal(err)
		}
		if caps.ObjectFormat != "sha1" || !caps.hasFeature("fetch", "shallow") || !caps.hasFeature("fetch", "filter") || !caps.hasFeature("ls-refs", "unborn") {
			t.Fatalf("%+v", caps)
		}
		// agent and server-option are accepted and not kept: the client has no use for them.
		if len(caps.Commands) != 2 {
			t.Fatalf("commands %v, want ls-refs and fetch only", caps.Commands)
		}
	})
	t.Run("without service header", func(t *testing.T) {
		if _, err := parseAdvertisement(strings.NewReader(good), "t"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("no object-format means sha1 and none is sent", func(t *testing.T) {
		caps, err := parseAdvertisement(strings.NewReader(advert("version 2\n", "fetch=shallow\n")+flush), "t")
		if err != nil {
			t.Fatal(err)
		}
		b, err := commandRequest(caps, "fetch")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b.bytes()), "object-format") {
			t.Fatal("object-format sent although not advertised")
		}
	})
	tests := []struct {
		name string
		in   string
		want error
		msg  string
	}{
		{"protocol v1 ref advertisement", pk("# service=git-upload-pack\n") + flush + pk("0123456789abcdef0123456789abcdef01234567 HEAD\x00multi_ack side-band-64k\n") + flush, ErrProtocolV2Required, ""},
		{"explicit version 1", pk("# service=git-upload-pack\n") + flush + pk("version 1\n") + flush, ErrProtocolV2Required, ""},
		{"dumb server text", "x", io.ErrUnexpectedEOF, ""},
		{"wrong service", pk("# service=git-receive-pack\n") + flush + good, ErrProtocol, "unexpected service line"},
		{"service line without flush", pk("# service=git-upload-pack\n") + good, ErrProtocol, "flush"},
		{"duplicate capability", advert("version 2\n", "fetch=shallow\n", "fetch=shallow\n") + flush, ErrProtocol, "twice"},
		{"bad key", advert("version 2\n", "fe tch\n") + flush, ErrProtocol, "invalid"},
		{"bad value", advert("version 2\n", "agent=\x01x\n") + flush, ErrProtocol, "invalid value"},
		{"object-format without value", advert("version 2\n", "object-format\n") + flush, ErrProtocol, "no value"},
		{"sha256 only", advert("version 2\n", "fetch=shallow\n", "object-format=sha256\n") + flush, ErrUnsupported, "sha256"},
		{"trailing data", good + "0000", ErrProtocol, "after the final flush"},
		{"no final flush", advert("version 2\n", "fetch=shallow\n"), io.ErrUnexpectedEOF, ""},
		{"empty body", "", io.ErrUnexpectedEOF, ""},
		{"error packet", pk("ERR access denied\n"), nil, "access denied"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseAdvertisement(strings.NewReader(tt.in), "t")
			if err == nil {
				t.Fatal("expected an error")
			}
			if tt.want != nil && !errors.Is(err, tt.want) {
				t.Fatalf("want %v, got %v", tt.want, err)
			}
			if !strings.Contains(err.Error(), tt.msg) {
				t.Fatalf("error %q does not contain %q", err, tt.msg)
			}
		})
	}
}

func TestCommandRequestNeedsAdvertisedCommand(t *testing.T) {
	caps := &Capabilities{Commands: map[string][]string{"fetch": {"shallow"}}}
	if _, err := commandRequest(caps, "ls-refs"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("got %v", err)
	}
}

func TestParseRefLine(t *testing.T) {
	id := strings.Repeat("ab", 20)
	r, err := parseRefLine("t", id+" refs/heads/main symref-target:refs/heads/x peeled:"+id)
	if err != nil || r.Name != "refs/heads/main" || r.SymrefTarget != "refs/heads/x" || r.Peeled != id {
		t.Fatalf("%+v %v", r, err)
	}
	for _, bad := range []string{id, "unborn HEAD", "xyz refs/heads/a", id + " refs/heads/a bogus:1", id + " refs/heads/a peeled:zz", id + " refs/heads/a symref-target:"} {
		if _, err := parseRefLine("t", bad); !errors.Is(err, ErrProtocol) {
			t.Errorf("%q: want protocol error, got %v", bad, err)
		}
	}
}

type nopCloser struct{ io.Reader }

func (nopCloser) Close() error { return nil }

func TestParseFetchResponse(t *testing.T) {
	const commit = "0123456789abcdef0123456789abcdef01234567"
	band := func(b byte, s string) string { return pk(string([]byte{b}) + s) }
	t.Run("shallow-info then packfile", func(t *testing.T) {
		in := pk("shallow-info\n") + pk("shallow "+commit) + delim + pk("packfile\n") + band(2, "progress") + band(1, "PACK") + band(1, "data") + flush
		pack, err := parseFetchResponse(nopCloser{strings.NewReader(in)}, commit)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(pack)
		if err != nil || string(b) != "PACKdata" {
			t.Fatalf("%q %v", b, err)
		}
	})
	t.Run("packfile only (root commit)", func(t *testing.T) {
		pack, err := parseFetchResponse(nopCloser{strings.NewReader(pk("packfile\n") + band(1, "x") + flush)}, commit)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := io.ReadAll(pack); err != nil || string(b) != "x" {
			t.Fatalf("%q %v", b, err)
		}
	})
	headerErrs := []struct{ name, in, msg string }{
		{"acknowledgments", pk("acknowledgments\n") + pk("NAK\n") + flush, "unexpected section"},
		{"wanted-refs", pk("wanted-refs\n") + flush, "unexpected section"},
		{"packfile-uris", pk("packfile-uris\n") + flush, "unexpected section"},
		{"flush first", flush, "section header"},
		{"ERR packet", pk("ERR upload-pack: not our ref abc\n"), "not our ref"},
		{"foreign shallow", pk("shallow-info\n") + pk("shallow "+strings.Repeat("ab", 20)+"\n") + delim, "only the wanted commit"},
		{"unshallow", pk("shallow-info\n") + pk("unshallow "+commit+"\n") + delim, "unshallow"},
		{"shallow-info ends with flush", pk("shallow-info\n") + pk("shallow "+commit+"\n") + flush, "delim"},
		{"shallow twice", pk("shallow-info\n") + delim + pk("shallow-info\n") + delim, "twice"},
		{"truncated", pk("shallow-info\n"), "ended early"},
	}
	for _, tt := range headerErrs {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseFetchResponse(nopCloser{strings.NewReader(tt.in)}, commit)
			if err == nil || !strings.Contains(err.Error(), tt.msg) {
				t.Fatalf("want error containing %q, got %v", tt.msg, err)
			}
		})
	}
	t.Run("ERR packet for an object the server does not have", func(t *testing.T) {
		_, err := parseFetchResponse(nopCloser{strings.NewReader(pk("ERR upload-pack: not our ref abc\n"))}, commit)
		if !errors.Is(err, ErrNotOurRef) {
			t.Fatalf("want ErrNotOurRef, got %v", err)
		}
		_, err = parseFetchResponse(nopCloser{strings.NewReader(pk("ERR access denied\n"))}, commit)
		if _, remote := errors.AsType[*RemoteError](err); !remote || errors.Is(err, ErrNotOurRef) {
			t.Fatalf("want a RemoteError that is not ErrNotOurRef, got %v", err)
		}
	})
	streamErrs := []struct {
		name, in, msg string
		want          error
	}{
		{"fatal on channel 3", band(1, "PA") + band(3, "pack-objects died"), "pack-objects died", nil},
		{"unknown channel", band(9, "x"), "unknown side-band", ErrProtocol},
		{"empty packet", pk(""), "side-band byte", ErrProtocol},
		{"delim in pack", band(1, "x") + delim, "delim", ErrProtocol},
		{"cut before flush", band(1, "x"), "", io.ErrUnexpectedEOF},
		{"data after flush", band(1, "x") + flush + "0000", "after the final flush", ErrProtocol},
	}
	for _, tt := range streamErrs {
		t.Run(tt.name, func(t *testing.T) {
			pack, err := parseFetchResponse(nopCloser{strings.NewReader(pk("packfile\n") + tt.in)}, commit)
			if err != nil {
				t.Fatal(err)
			}
			_, err = io.ReadAll(pack)
			if err == nil || !strings.Contains(err.Error(), tt.msg) || (tt.want != nil && !errors.Is(err, tt.want)) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestCheckSymlinks(t *testing.T) {
	link := func(p, target string) Entry { return Entry{Path: p, Kind: KindSymlink, LinkTarget: target} }
	file := func(p string) Entry { return Entry{Path: p} }
	tests := []struct {
		name    string
		entries []Entry
		wantErr string
	}{
		{"sibling", []Entry{file("a/b"), link("a/l", "b")}, ""},
		{"up and down inside", []Entry{file("x/y"), link("a/l", "../x/y")}, ""},
		{"to root via dot dot", []Entry{link("a/l", "..")}, ""},
		{"dangling", []Entry{link("l", "nowhere")}, ""},
		{"escape one level", []Entry{link("l", "..")}, "escapes the tree"},
		{"escape from depth", []Entry{link("a/b/l", "../../..")}, "escapes the tree"},
		{"escape after descending", []Entry{link("a/l", "b/../../..")}, "escapes the tree"},
		{"absolute", []Entry{link("l", "/etc/passwd")}, "absolute target"},
		{"chain escape through a shallower link", []Entry{link("a/b/s", ".."), link("u", "a/b/s/../..")}, "escapes the tree"},
		{"chain stays inside", []Entry{link("a/s", "b"), file("a/b/f"), link("u", "a/s/f")}, ""},
		{"chain to absolute", []Entry{link("a", "/x"), link("l", "a/y")}, "absolute target"},
		{"loop", []Entry{link("a", "b"), link("b", "a")}, "symlink hops"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkSymlinks(tt.entries)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatal(err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr) || !errors.Is(err, ErrUnsupported)):
				t.Fatalf("want ErrUnsupported containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestValidName(t *testing.T) {
	for _, ok := range []string{"a", "models", "file.txt", ".gitattributes", ".lfsconfig", "a b"} {
		if err := validName(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", ".", "..", ".git", ".GIT", "a/b", "a\x00b"} {
		if err := validName(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestNewClientValidation(t *testing.T) {
	for _, bad := range []string{
		"", "ftp://h/r.git", "git@h:r.git", "http://", "https://u:p@h/r.git", "https://u@h/r.git", "https://h/r.git?x=1", "https://h/r.git#f", "https://h/r.git?",
	} {
		if _, err := NewClient(bad, transport.Credentials{}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	c, err := NewClient("https://h.example/r.git/", transport.Credentials{})
	if err != nil || c.base != "https://h.example/r.git" {
		t.Fatalf("trailing slash must be stripped: %v %v", c, err)
	}
}

// A read error in the middle of a packet stream is not a protocol violation and keeps its type.
func TestPktReaderKeepsReadErrors(t *testing.T) {
	boom := errors.New("connection reset")
	for _, in := range []string{"", "00", "0010abc"} {
		r := newPktReader(io.MultiReader(strings.NewReader(in), iotest.ErrReader(boom)))
		_, err := r.next()
		if !errors.Is(err, boom) || errors.Is(err, ErrProtocol) {
			t.Errorf("after %q: got %v", in, err)
		}
	}
}
