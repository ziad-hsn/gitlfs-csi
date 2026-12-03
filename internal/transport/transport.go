// Package transport holds the HTTP pieces the Git and LFS clients share: credentials that do not
// print, the rules for a base URL, connect timeouts, and a request function that bounds the wait
// for response headers and the silence between two reads of a response body.
package transport

import (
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

// IsZero reports whether the credentials are empty, which means anonymous access.
func (c Credentials) IsZero() bool { return c == Credentials{} }

// String never reveals the secret.
func (c Credentials) String() string {
	if c.IsZero() {
		return "Credentials{anonymous}"
	}
	return "Credentials{redacted}"
}

// GoString never reveals the secret.
func (c Credentials) GoString() string { return c.String() }

// ErrActivityTimeout is the cause of a request cancelled because the server went quiet.
var ErrActivityTimeout = errors.New("no data received within the activity timeout")

// Default timeouts.
const (
	DefaultConnectTimeout  = 10 * time.Second
	DefaultResponseTimeout = 2 * time.Minute
	DefaultActivityTimeout = 30 * time.Second
)

// Timeouts bound one request. There is no total timeout: a download may take as long as it keeps
// making progress.
type Timeouts struct {
	// Response bounds the wait for the response headers.
	Response time.Duration
	// Activity bounds the silence between two reads of the response body.
	Activity time.Duration
}

// DefaultTimeouts returns the default response and activity timeouts.
func DefaultTimeouts() Timeouts {
	return Timeouts{Response: DefaultResponseTimeout, Activity: DefaultActivityTimeout}
}

// Validate reports whether both timeouts are positive.
func (t Timeouts) Validate() error {
	if t.Response <= 0 || t.Activity <= 0 {
		return errors.New("timeouts must be positive")
	}
	return nil
}

// BaseURL validates a URL that request paths are appended to and returns it without a trailing
// slash. The URL must use http or https, have a host, and carry no userinfo, query or fragment.
// The error does not contain the URL, in case it carried a credential.
func BaseURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", WithoutURL(err)
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return "", errors.New("scheme must be http or https")
	case u.User != nil:
		return "", errors.New("must not contain userinfo (credentials are passed separately)")
	case u.Hostname() == "":
		return "", errors.New("missing host")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return "", errors.New("must not contain a query or fragment")
	}
	return strings.TrimSuffix(u.String(), "/"), nil
}

// UserAgent is the User-Agent header of every request.
const UserAgent = "lfs-csi-driver"

// RefuseRedirect is a redirect policy that fails and names the target. A client that sends
// credentials with its first request uses it: a redirect could carry them somewhere unintended,
// so the configured URL has to be the final one.
func RefuseRedirect(req *http.Request, _ []*http.Request) error {
	return fmt.Errorf("server redirected to %s://%s%s; redirects are not followed, configure the final URL", req.URL.Scheme, req.URL.Host, req.URL.Path)
}

// NewHTTPClient returns a client with the connect and TLS handshake timeouts, no total timeout,
// and the given redirect policy.
func NewHTTPClient(checkRedirect func(req *http.Request, via []*http.Request) error) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: DefaultConnectTimeout, KeepAlive: 30 * time.Second}).DialContext
	t.TLSHandshakeTimeout = DefaultConnectTimeout
	t.ExpectContinueTimeout = time.Second
	return &http.Client{Transport: t, CheckRedirect: checkRedirect}
}

// Do sends req. On success the response body enforces t.Activity and must be closed; closing it
// releases the request. Waiting longer than t.Response for the headers, or longer than
// t.Activity between two reads, fails with an error that wraps ErrActivityTimeout. Errors do not
// contain the request URL.
func Do(hc *http.Client, req *http.Request, t Timeouts) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	timer := time.AfterFunc(t.Response, func() { cancel(ErrActivityTimeout) })

	resp, err := hc.Do(req.WithContext(ctx))
	if err != nil {
		timer.Stop()
		cause := context.Cause(ctx)
		cancel(nil)
		if errors.Is(cause, ErrActivityTimeout) {
			return nil, fmt.Errorf("no response headers within %s: %w", t.Response, ErrActivityTimeout)
		}
		return nil, WithoutURL(err)
	}
	timer.Reset(t.Activity)
	resp.Body = &activityBody{rc: resp.Body, timer: timer, d: t.Activity, ctx: ctx, cancel: cancel}
	return resp, nil
}

// WithoutURL drops the URL that net/http and net/url put into their errors. A URL may carry a
// credential or a signature, so it stays out of error messages.
func WithoutURL(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return ue.Err
	}
	return err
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
	if err != nil && !errors.Is(err, io.EOF) && errors.Is(context.Cause(b.ctx), ErrActivityTimeout) {
		err = fmt.Errorf("%w (%s)", ErrActivityTimeout, b.d)
	}
	return n, err
}

func (b *activityBody) Close() error {
	b.timer.Stop()
	err := b.rc.Close()
	b.cancel(nil)
	return err
}

// Printable returns b cut to limit bytes, with everything outside printable ASCII replaced. It is
// for server-supplied text that goes into an error message.
func Printable(b []byte, limit int) string {
	if len(b) > limit {
		b = b[:limit]
	}
	var sb strings.Builder
	for _, c := range b {
		switch {
		case c == '\n' || c == '\t':
			sb.WriteByte(' ')
		case c >= 0x20 && c < 0x7f:
			sb.WriteByte(c)
		default:
			sb.WriteByte('?')
		}
	}
	return strings.TrimSpace(sb.String())
}
