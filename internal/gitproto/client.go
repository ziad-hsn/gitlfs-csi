package gitproto

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// Client talks to one Git repository over smart HTTP. It holds no state beyond its configuration
// and is safe for concurrent use.
type Client struct {
	base     string
	creds    transport.Credentials
	http     *http.Client
	timeouts transport.Timeouts
}

// NewClient validates the repository URL and returns a client for it. The URL must use http or
// https, have a host, and carry no userinfo, query or fragment; one trailing slash is dropped as
// the protocol requires.
func NewClient(rawURL string, creds transport.Credentials) (*Client, error) {
	base, err := transport.BaseURL(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid repository URL: %w", err)
	}
	return &Client{
		base:     base,
		creds:    creds,
		http:     transport.NewHTTPClient(transport.RefuseRedirect),
		timeouts: transport.DefaultTimeouts(),
	}, nil
}

// do sends a request and returns the response body if the status is 200 and the Content-Type
// matches wantType. Any other outcome is an error and the body is already closed.
func (c *Client) do(ctx context.Context, op, method, path, wantType string, extra http.Header, body []byte) (io.ReadCloser, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, transport.WithoutURL(err))
	}
	req.Header.Set("User-Agent", transport.UserAgent)
	req.Header.Set("Git-Protocol", "version=2")
	for k, v := range extra {
		req.Header[k] = v
	}
	if !c.creds.IsZero() {
		req.SetBasicAuth(c.creds.Username, c.creds.Password)
	}

	resp, err := transport.Do(c.http, req, c.timeouts)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if resp.StatusCode != http.StatusOK {
		serr := transport.StatusErrorFrom(op, resp)
		resp.Body.Close()
		return nil, serr
	}
	if got := mediaType(resp.Header.Get("Content-Type")); got != wantType {
		resp.Body.Close()
		return nil, protocolErrorf("%s: Content-Type is %q, want %q (not a smart git server, or the path is wrong)", op, got, wantType)
	}
	return resp.Body, nil
}

func mediaType(ct string) string {
	mt, _, _ := strings.Cut(ct, ";")
	return strings.ToLower(strings.TrimSpace(mt))
}
