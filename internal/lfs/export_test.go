package lfs

import (
	"net/http"
	"time"
)

// SetClock replaces the client's clock.
func (c *Client) SetClock(now func() time.Time) { c.now = now }

// WrapTransports puts wrap around the transports of both HTTP clients, so that a test can watch
// the requests the client really sends.
func (c *Client) WrapTransports(wrap func(http.RoundTripper) http.RoundTripper) {
	c.api.Transport = wrap(c.api.Transport)
	c.objects.Transport = wrap(c.objects.Transport)
}
