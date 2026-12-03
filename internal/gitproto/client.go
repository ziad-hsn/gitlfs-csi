package gitproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

const userAgent = "lfs-csi-driver"

// Client talks to one Git repository over smart HTTP. It holds no state beyond its configuration
// and is safe for concurrent use.
type Client struct {
	base     string
	creds    transport.Credentials
	http     *http.Client
	timeouts transport.Timeouts
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient replaces the HTTP client. Its Timeout must be zero (the timeouts of this package
// apply instead) and it must not follow redirects; NewClient checks both.
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// WithResponseTimeout bounds the wait for the response headers of a request.
func WithResponseTimeout(d time.Duration) Option {
	return func(c *Client) { c.timeouts.Response = d }
}

// WithActivityTimeout bounds the silence between two reads of a response body.
func WithActivityTimeout(d time.Duration) Option {
	return func(c *Client) { c.timeouts.Activity = d }
}

// NewClient validates the repository URL and returns a client for it. The URL must use http or
// https, have a host, and carry no userinfo, query or fragment; one trailing slash is dropped as
// the protocol requires.
func NewClient(rawURL string, creds transport.Credentials, opts ...Option) (*Client, error) {
	base, err := transport.BaseURL(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid repository URL: %w", err)
	}
	c := &Client{base: base, creds: creds, timeouts: transport.DefaultTimeouts()}
	for _, o := range opts {
		o(c)
	}
	if c.http == nil {
		c.http = transport.NewHTTPClient(refuseRedirect)
	}
	if c.http.Timeout != 0 {
		return nil, errors.New("HTTP client must not set a total Timeout; use WithResponseTimeout and WithActivityTimeout")
	}
	if c.http.CheckRedirect == nil {
		return nil, errors.New("HTTP client must refuse redirects (set CheckRedirect)")
	}
	if err := c.timeouts.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// refuseRedirect fails a redirect and names its target. Credentials are sent with the first
// request, so a redirect could carry them somewhere unintended; the caller configures the exact
// repository URL instead.
func refuseRedirect(req *http.Request, _ []*http.Request) error {
	return fmt.Errorf("server redirected to %s://%s%s; redirects are not followed, configure the final URL", req.URL.Scheme, req.URL.Host, req.URL.Path)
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
	req.Header.Set("User-Agent", userAgent)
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
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		herr := &HTTPError{
			Op:         op,
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       transport.Printable(snippet, 256),
		}
		if resp.StatusCode == http.StatusUnauthorized {
			herr.Challenge = transport.Printable([]byte(resp.Header.Get("WWW-Authenticate")), 200)
		}
		resp.Body.Close()
		return nil, herr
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
