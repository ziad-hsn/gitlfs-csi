package lfs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

func TestParseContentRange(t *testing.T) {
	for value, want := range map[string]contentRange{
		"bytes 1000-8388735/8388736": {1000, 8388735, 8388736},
		"bytes 0-0/1":                {0, 0, 1},
		"bytes 5-9/*":                {5, 9, -1},
	} {
		if got, ok := parseContentRange(value); !ok || got != want {
			t.Errorf("%q: got %+v, %v", value, got, ok)
		}
	}
	for _, bad := range []string{"", "bytes */100", "bytes 5-9", "items 5-9/10", "bytes 5-9/10 ", "bytes -9/10", "bytes 99999999999999999999-9/10"} {
		if got, ok := parseContentRange(bad); ok {
			t.Errorf("%q accepted as %+v", bad, got)
		}
	}
}

func TestClassify(t *testing.T) {
	obj := Object{OID: oidA, Size: 100}
	tests := []struct {
		name         string
		status       int
		length       int64
		contentRange string
		have         int64
		want         answer
		wantErr      string // "status", "protocol" or ""
	}{
		{"whole object", 200, 100, "", 0, answerWhole, ""},
		{"whole object, length unknown", 200, -1, "", 0, answerWhole, ""},
		{"whole object, other length", 200, 99, "", 0, 0, "protocol"},
		{"range ignored", 200, 100, "", 40, answerWhole, ""},
		{"rest of the object", 206, 60, "bytes 40-99/100", 40, answerRest, ""},
		{"rest, total unknown", 206, 60, "bytes 40-99/*", 40, answerRest, ""},
		{"range starts elsewhere", 206, 70, "bytes 30-99/100", 40, answerAskAgain, ""},
		{"range ends early", 206, 10, "bytes 40-49/100", 40, answerAskAgain, ""},
		{"range of another total", 206, 60, "bytes 40-99/200", 40, answerAskAgain, ""},
		{"no Content-Range", 206, 60, "", 40, answerAskAgain, ""},
		{"range refused", 416, 0, "", 40, answerAskAgain, ""},
		{"partial answer to a full request", 206, 100, "bytes 0-99/100", 0, 0, "status"},
		{"range refused on a full request", 416, 0, "", 0, 0, "status"},
		{"not found", 404, 0, "", 0, 0, "status"},
		{"unauthorized on resume", 401, 0, "", 40, 0, "status"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: tt.status, Status: http.StatusText(tt.status), Header: http.Header{}, ContentLength: tt.length, Body: http.NoBody}
			defer resp.Body.Close()
			if tt.contentRange != "" {
				resp.Header.Set("Content-Range", tt.contentRange)
			}
			got, err := classify(resp, tt.have, obj)
			switch tt.wantErr {
			case "":
				if err != nil || got != tt.want {
					t.Fatalf("got %v, %v; want %v", got, err, tt.want)
				}
			case "status":
				var se *transport.StatusError
				if !errors.As(err, &se) || se.StatusCode != tt.status || !strings.Contains(err.Error(), oidA) {
					t.Fatalf("got %v", err)
				}
			case "protocol":
				if !errors.Is(err, ErrProtocol) {
					t.Fatalf("got %v", err)
				}
			}
		})
	}
}

func TestReceive(t *testing.T) {
	var out bytes.Buffer
	if err := receive(strings.NewReader("12345"), &out, 5); err != nil || out.String() != "12345" {
		t.Fatalf("exact: %q, %v", out.String(), err)
	}
	if err := receive(strings.NewReader(""), io.Discard, 0); err != nil {
		t.Fatalf("empty: %v", err)
	}
	if err := receive(strings.NewReader("123"), io.Discard, 5); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short: %v", err)
	}
	out.Reset()
	if err := receive(strings.NewReader("123456"), &out, 5); !errors.Is(err, ErrProtocol) || out.String() != "12345" {
		t.Fatalf("long: %q, %v", out.String(), err)
	}
	boom := errors.New("reset")
	if err := receive(io.MultiReader(strings.NewReader("12"), errReader{boom}), io.Discard, 5); !errors.Is(err, boom) {
		t.Fatalf("read error: %v", err)
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestAddCredentials(t *testing.T) {
	creds := transport.Credentials{Username: "u", Password: "p"}
	withCreds, err := NewClient("https://lfs.example.test/repo/info/lfs", creds)
	if err != nil {
		t.Fatal(err)
	}
	anonymous, err := NewClient("https://lfs.example.test/repo/info/lfs", transport.Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	request := func(href string, header map[string]string) *http.Request {
		req, err := http.NewRequest(http.MethodGet, href, nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range header {
			req.Header.Set(k, v)
		}
		return req
	}
	tests := []struct {
		name   string
		client *Client
		action Action
		header map[string]string
		want   bool
	}{
		{"same server, left to the client", withCreds, Action{Href: "https://lfs.example.test/objects/a"}, nil, true},
		{"same server, default port written out", withCreds, Action{Href: "https://lfs.example.test:443/objects/a"}, nil, true},
		{"same server, marked authenticated", withCreds, Action{Href: "https://lfs.example.test/objects/a", Authenticated: true}, nil, false},
		{"same server, action brings Authorization", withCreds, Action{Href: "https://lfs.example.test/objects/a"}, map[string]string{"authorization": "Bearer x"}, false},
		{"another host", withCreds, Action{Href: "https://storage.example.test/a"}, nil, false},
		{"same host, another port", withCreds, Action{Href: "https://lfs.example.test:8443/objects/a"}, nil, false},
		{"same host over http", withCreds, Action{Href: "http://lfs.example.test/objects/a"}, nil, false},
		{"no credentials configured", anonymous, Action{Href: "https://lfs.example.test/objects/a"}, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.client.addCredentials(tt.action, request(tt.action.Href, tt.header)); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFollowDownload(t *testing.T) {
	request := func(rawURL string) *http.Request {
		u, err := url.Parse(rawURL)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Request{URL: u, Header: http.Header{
			"Authorization":   {"Basic eA=="},
			"X-Storage-Token": {"secret"},
			"User-Agent":      {transport.UserAgent},
			"Accept-Encoding": {"identity"},
			"Range":           {"bytes=10-"},
		}}
	}
	first := request("https://lfs.example.test/objects/a")

	t.Run("same host keeps the headers", func(t *testing.T) {
		next := request("https://lfs.example.test/storage/a")
		if err := followDownload(next, []*http.Request{first}); err != nil || len(next.Header) != 5 {
			t.Fatalf("%v, %v", err, next.Header)
		}
	})
	t.Run("another host keeps only the transfer headers", func(t *testing.T) {
		next := request("https://storage.example.test/a?sig=x")
		if err := followDownload(next, []*http.Request{first}); err != nil {
			t.Fatal(err)
		}
		if len(next.Header) != 3 || next.Header.Get("Range") != "bytes=10-" || next.Header.Get("Authorization") != "" || next.Header.Get("X-Storage-Token") != "" {
			t.Fatalf("%v", next.Header)
		}
	})
	t.Run("back to the first host after another one", func(t *testing.T) {
		mid := request("https://storage.example.test/a")
		next := request("https://lfs.example.test/final")
		if err := followDownload(next, []*http.Request{first, mid}); err != nil || next.Header.Get("Authorization") == "" {
			t.Fatalf("%v, %v", err, next.Header)
		}
	})
	t.Run("https to http is refused", func(t *testing.T) {
		if err := followDownload(request("http://lfs.example.test/a"), []*http.Request{first}); err == nil {
			t.Fatal("accepted")
		}
	})
	t.Run("http to https is followed", func(t *testing.T) {
		if err := followDownload(request("https://lfs.example.test/a"), []*http.Request{request("http://lfs.example.test/a")}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("at most 10 redirects", func(t *testing.T) {
		via := make([]*http.Request, 10)
		for i := range via {
			via[i] = first
		}
		if err := followDownload(request("https://lfs.example.test/b"), via); err == nil {
			t.Fatal("accepted")
		}
		if err := followDownload(request("https://lfs.example.test/b"), via[:9]); err != nil {
			t.Fatal(err)
		}
	})
}

// A partial file that already holds the whole object needs no request: it is checked and kept,
// or removed when its content is wrong.
func TestDownloadOfACompleteFile(t *testing.T) {
	c, err := NewClient("https://lfs.example.test/repo/info/lfs", transport.Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	content := []byte("the whole object")
	sum := sha256.Sum256(content)
	action := Action{Object: Object{OID: hex.EncodeToString(sum[:]), Size: int64(len(content))}, Href: "https://lfs.example.test/unreachable"}
	dir := t.TempDir()

	good := filepath.Join(dir, "good.partial")
	if err := os.WriteFile(good, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.download(context.Background(), action, good); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(good); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("file changed: %q, %v", got, err)
	}

	bad := filepath.Join(dir, "bad.partial")
	if err := os.WriteFile(bad, bytes.ToUpper(content), 0o600); err != nil {
		t.Fatal(err)
	}
	err = c.download(context.Background(), action, bad)
	if !errors.Is(err, ErrContentMismatch) || !strings.Contains(err.Error(), action.OID) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(bad); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the file with the wrong content is still there: %v", err)
	}
}
