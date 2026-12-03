package lfs

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// DefaultBatchSize is the number of objects one batch request carries, the default of the
// reference client.
const DefaultBatchSize = 100

// ErrProtocol is wrapped by every error caused by a response that violates the LFS API.
var ErrProtocol = errors.New("LFS protocol violation")

func protocolErrorf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrProtocol, fmt.Sprintf(format, args...))
}

// Client talks to one LFS endpoint. It holds no state beyond its configuration and is safe for
// concurrent use.
type Client struct {
	endpoint string
	// origin is scheme, host and port of the endpoint; the credentials go nowhere else.
	origin string
	creds  transport.Credentials
	// api sends batch requests and refuses redirects; objects downloads and follows them.
	api         *http.Client
	objects     *http.Client
	timeouts    transport.Timeouts
	batchSize   int
	concurrency int
	attempts    int
	progress    Progress
	now         func() time.Time
}

// Option configures a Client.
type Option func(*Client)

// WithBatchSize sets how many objects one batch request carries.
func WithBatchSize(n int) Option { return func(c *Client) { c.batchSize = n } }

// WithConcurrency sets how many objects Fetch downloads at the same time.
func WithConcurrency(n int) Option { return func(c *Client) { c.concurrency = n } }

// WithAttempts sets how many times Fetch tries one object or one batch request.
func WithAttempts(n int) Option { return func(c *Client) { c.attempts = n } }

// WithProgress makes the client report what it downloads.
func WithProgress(p Progress) Option { return func(c *Client) { c.progress = p } }

// NewClient validates the endpoint and returns a client for it. The endpoint is the URL of the
// LFS API, the one ResolveEndpoint returns; requests to it carry creds and do not follow
// redirects.
func NewClient(endpoint string, creds transport.Credentials, opts ...Option) (*Client, error) {
	base, err := transport.BaseURL(endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid LFS URL: %w", err)
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("invalid LFS URL: %w", transport.WithoutURL(err))
	}
	c := &Client{
		endpoint:    base,
		origin:      origin(u),
		creds:       creds,
		api:         transport.NewHTTPClient(transport.RefuseRedirect),
		objects:     transport.NewHTTPClient(followDownload),
		timeouts:    transport.DefaultTimeouts(),
		batchSize:   DefaultBatchSize,
		concurrency: DefaultConcurrency,
		attempts:    DefaultAttempts,
		progress:    noProgress{},
		now:         time.Now,
	}
	for _, o := range opts {
		o(c)
	}
	if c.batchSize < 1 || c.concurrency < 1 || c.attempts < 1 {
		return nil, errors.New("batch size, concurrency and attempts must each be at least 1")
	}
	if c.progress == nil {
		return nil, errors.New("progress must not be nil")
	}
	return c, nil
}
