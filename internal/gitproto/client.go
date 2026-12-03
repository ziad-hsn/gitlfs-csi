package gitproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Credentials are HTTP Basic credentials. The zero value means anonymous access. For token based
// servers the token is the password.
type Credentials struct {
	Username string
	Password string
}

// String never reveals the secret.
func (c Credentials) String() string {
	if c == (Credentials{}) {
		return "Credentials{anonymous}"
	}
	return "Credentials{redacted}"
}

// GoString never reveals the secret.
func (c Credentials) GoString() string { return c.String() }

// Default timeouts. There is no total timeout: a pack download may take as long as it keeps
// making progress.
const (
	DefaultConnectTimeout  = 10 * time.Second
	DefaultResponseTimeout = 2 * time.Minute
	DefaultActivityTimeout = 30 * time.Second
	userAgent              = "lfs-csi-driver"
)

// Client talks to one Git repository over smart HTTP. It holds no state beyond its configuration
// and is safe for concurrent use.
type Client struct {
	base            string
	creds           Credentials
	http            *http.Client
	responseTimeout time.Duration
	activityTimeout time.Duration
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient replaces the HTTP client. Its Timeout must be zero (activity timeouts are
// enforced by this package) and it must not follow redirects; NewClient checks both.
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// WithResponseTimeout bounds the wait for the response headers of a request.
func WithResponseTimeout(d time.Duration) Option { return func(c *Client) { c.responseTimeout = d } }

// WithActivityTimeout bounds the silence between two reads of a response body.
func WithActivityTimeout(d time.Duration) Option { return func(c *Client) { c.activityTimeout = d } }

// NewClient validates the repository URL and returns a client for it. The URL must use http or
// https, have a host, and carry no userinfo, query or fragment; one trailing slash is dropped as
// the protocol requires.
func NewClient(rawURL string, creds Credentials, opts ...Option) (*Client, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the URL itself is dropped from the message
		}
		return nil, fmt.Errorf("invalid repository URL: %w", err)
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, fmt.Errorf("invalid repository URL: scheme must be http or https")
	case u.User != nil:
		return nil, fmt.Errorf("invalid repository URL: must not contain userinfo (pass Credentials instead)")
	case u.Hostname() == "":
		return nil, fmt.Errorf("invalid repository URL: missing host")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return nil, fmt.Errorf("invalid repository URL: must not contain a query or fragment")
	}
	c := &Client{
		base:            strings.TrimSuffix(u.String(), "/"),
		creds:           creds,
		responseTimeout: DefaultResponseTimeout,
		activityTimeout: DefaultActivityTimeout,
	}
	for _, o := range opts {
		o(c)
	}
	if c.http == nil {
		c.http = newHTTPClient()
	}
	if c.http.Timeout != 0 {
		return nil, errors.New("HTTP client must not set a total Timeout; use WithResponseTimeout and WithActivityTimeout")
	}
	if c.http.CheckRedirect == nil {
		return nil, errors.New("HTTP client must refuse redirects (set CheckRedirect)")
	}
	if c.responseTimeout <= 0 || c.activityTimeout <= 0 {
		return nil, errors.New("timeouts must be positive")
	}
	return c, nil
}

func newHTTPClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: DefaultConnectTimeout, KeepAlive: 30 * time.Second}).DialContext
	t.TLSHandshakeTimeout = DefaultConnectTimeout
	t.ExpectContinueTimeout = time.Second
	// Credentials are sent preemptively, so a redirect could carry them somewhere unintended.
	// Redirects are therefore an error; the caller configures the exact repository URL.
	return &http.Client{
		Transport: t,
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			return fmt.Errorf("server redirected to %s://%s%s; redirects are not followed, configure the final URL", req.URL.Scheme, req.URL.Host, req.URL.Path)
		},
	}
}

// response is an HTTP response whose body enforces the activity timeout.
type response struct {
	body   io.ReadCloser
	header http.Header
}

// activityBody wraps a response body: the request is cancelled when no read completes within the
// activity timeout, and Close releases the request.
type activityBody struct {
	rc     io.ReadCloser
	timer  *time.Timer
	d      time.Duration
	ctx    context.Context
	cancel context.CancelCauseFunc
}

func (b *activityBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.timer.Reset(b.d)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		if cause := context.Cause(b.ctx); cause != nil && errors.Is(cause, ErrActivityTimeout) {
			err = fmt.Errorf("%w (%s)", ErrActivityTimeout, b.d)
		}
	}
	return n, err
}

func (b *activityBody) Close() error {
	b.timer.Stop()
	err := b.rc.Close()
	b.cancel(nil)
	return err
}

// do sends a request and returns the response if the status is 200 and the Content-Type matches
// wantType. Any other outcome is an error and the body is already closed.
func (c *Client) do(ctx context.Context, op, method, path, wantType string, extra http.Header, body []byte) (*response, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	timer := time.AfterFunc(c.responseTimeout, func() { cancel(ErrActivityTimeout) })

	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		timer.Stop()
		cancel(nil)
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Git-Protocol", "version=2")
	for k, v := range extra {
		req.Header[k] = v
	}
	if c.creds != (Credentials{}) {
		req.SetBasicAuth(c.creds.Username, c.creds.Password)
	}

	resp, err := c.http.Do(req) //nolint:bodyclose // the body is closed through activityBody
	if err != nil {
		timer.Stop()
		cause := context.Cause(ctx)
		cancel(nil)
		if cause != nil && errors.Is(cause, ErrActivityTimeout) {
			return nil, fmt.Errorf("%s: no response headers within %s: %w", op, c.responseTimeout, ErrActivityTimeout)
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // never echo the URL back
		}
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	timer.Reset(c.activityTimeout)
	ab := &activityBody{rc: resp.Body, timer: timer, d: c.activityTimeout, ctx: ctx, cancel: cancel}

	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(ab, 256))
		herr := &HTTPError{
			Op:         op,
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       printable(snippet, 256),
		}
		if resp.StatusCode == http.StatusUnauthorized {
			herr.Challenge = printable([]byte(resp.Header.Get("WWW-Authenticate")), 200)
		}
		ab.Close()
		return nil, herr
	}
	if got := mediaType(resp.Header.Get("Content-Type")); got != wantType {
		ab.Close()
		return nil, protocolErrorf("%s: Content-Type is %q, want %q (not a smart git server, or the path is wrong)", op, got, wantType)
	}
	return &response{body: ab, header: resp.Header}, nil
}

func mediaType(ct string) string {
	mt, _, _ := strings.Cut(ct, ";")
	return strings.ToLower(strings.TrimSpace(mt))
}
