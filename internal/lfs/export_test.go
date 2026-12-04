package lfs

import (
	"context"
	"net/http"
	"time"
)

// Batch sends the batch request the way Fetch does.
func (c *Client) Batch(ctx context.Context, objects []Object) ([]Action, error) {
	return c.batch(ctx, objects)
}

// SetBatchSize sets how many objects one batch request carries.
func (c *Client) SetBatchSize(n int) { c.batchSize = n }

// SetClock replaces the client's clock.
func (c *Client) SetClock(now func() time.Time) { c.now = now }

// WrapTransports puts wrap around the transports of both HTTP clients, so that a test can watch
// the requests the client really sends.
func (c *Client) WrapTransports(wrap func(http.RoundTripper) http.RoundTripper) {
	c.api.Transport = wrap(c.api.Transport)
	c.objects.Transport = wrap(c.objects.Transport)
}
