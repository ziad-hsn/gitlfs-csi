package lfs

import (
	"errors"
	"fmt"
	"net/http"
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
	endpoint  string
	creds     transport.Credentials
	api       *http.Client
	timeouts  transport.Timeouts
	batchSize int
	now       func() time.Time
}

// Option configures a Client.
type Option func(*Client)

// WithBatchSize sets how many objects one batch request carries.
func WithBatchSize(n int) Option { return func(c *Client) { c.batchSize = n } }

// NewClient validates the endpoint and returns a client for it. The endpoint is the URL of the
// LFS API, the one ResolveEndpoint returns; requests to it carry creds and do not follow
// redirects.
func NewClient(endpoint string, creds transport.Credentials, opts ...Option) (*Client, error) {
	base, err := transport.BaseURL(endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid LFS URL: %w", err)
	}
	c := &Client{
		endpoint:  base,
		creds:     creds,
		api:       transport.NewHTTPClient(transport.RefuseRedirect),
		timeouts:  transport.DefaultTimeouts(),
		batchSize: DefaultBatchSize,
		now:       time.Now,
	}
	for _, o := range opts {
		o(c)
	}
	if c.batchSize < 1 {
		return nil, errors.New("batch size must be at least 1")
	}
	return c, nil
}
