package lfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

func status(code int, retryAfter time.Duration) error {
	return &transport.StatusError{Op: "download", StatusCode: code, Status: http.StatusText(code), RetryAfter: retryAfter}
}

func TestRetryDelay(t *testing.T) {
	diskFull := &fs.PathError{Op: "write", Path: "/store/tmp/x.partial", Err: syscall.ENOSPC}
	reset := &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
	tests := []struct {
		name    string
		err     error
		attempt int
		want    time.Duration
		again   bool
	}{
		{"503, first attempt", status(503, 0), 1, 250 * time.Millisecond, true},
		{"503, third attempt", status(503, 0), 3, time.Second, true},
		{"503, sixth attempt", status(503, 0), 6, 8 * time.Second, true},
		{"503, capped", status(503, 0), 7, 10 * time.Second, true},
		{"503, far beyond the cap", status(503, 0), 60, 10 * time.Second, true},
		{"503 with Retry-After", status(503, 90*time.Second), 1, 90 * time.Second, true},
		{"429 with Retry-After", status(429, 2*time.Second), 5, 2 * time.Second, true},
		{"408", status(408, 0), 1, 250 * time.Millisecond, true},
		{"500", status(500, 0), 2, 500 * time.Millisecond, true},
		{"502", status(502, 0), 1, 250 * time.Millisecond, true},
		{"504", status(504, 0), 1, 250 * time.Millisecond, true},
		{"401", status(401, 0), 1, 0, false},
		{"403", status(403, 0), 1, 0, false},
		{"404", status(404, 0), 1, 0, false},
		{"410", status(410, 0), 1, 0, false},
		{"404 with Retry-After", status(404, time.Minute), 1, 0, false},
		{"507", status(507, 0), 1, 0, false},
		{"wrapped 503", fmt.Errorf("batch: %w", status(503, 0)), 1, 250 * time.Millisecond, true},
		{"activity timeout", fmt.Errorf("download: %w", transport.ErrActivityTimeout), 1, 250 * time.Millisecond, true},
		{"body ended early", fmt.Errorf("download: %w", io.ErrUnexpectedEOF), 1, 250 * time.Millisecond, true},
		{"connection closed before the answer", io.EOF, 1, 250 * time.Millisecond, true},
		{"connection reset", fmt.Errorf("download: %w", reset), 1, 250 * time.Millisecond, true},
		{"name does not resolve", &net.DNSError{Err: "no such host", Name: "lfs.example.test", IsNotFound: true}, 1, 250 * time.Millisecond, true},
		{"disk full", fmt.Errorf("download: %w", diskFull), 1, 0, false},
		{"content mismatch", fmt.Errorf("%w: object x", ErrContentMismatch), 1, 0, false},
		{"protocol violation", protocolErrorf("batch: bad"), 1, 0, false},
		{"refused object", &ObjectError{OID: oidA, Code: 404, Message: "gone"}, 1, 0, false},
		{"expired action", retryNow{status(403, 0)}, 4, 0, true},
		{"other error", errors.New("something else"), 1, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, again := retryDelay(tt.err, tt.attempt)
			if got != tt.want || again != tt.again {
				t.Fatalf("got %s, %v; want %s, %v", got, again, tt.want, tt.again)
			}
		})
	}
}

func testClient(t *testing.T, opts ...Option) *Client {
	t.Helper()
	c, err := NewClient("https://lfs.example.test/repo/info/lfs", transport.Credentials{}, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRetry(t *testing.T) {
	again := retryNow{errors.New("try again")}
	final := errors.New("no use trying")

	t.Run("stops at the first success", func(t *testing.T) {
		calls := 0
		err := testClient(t).retry(context.Background(), func() error {
			if calls++; calls < 3 {
				return again
			}
			return nil
		})
		if err != nil || calls != 3 {
			t.Fatalf("%v after %d calls", err, calls)
		}
	})
	t.Run("stops at an error that will not go away", func(t *testing.T) {
		calls := 0
		err := testClient(t).retry(context.Background(), func() error { calls++; return final })
		if !errors.Is(err, final) || calls != 1 {
			t.Fatalf("%v after %d calls", err, calls)
		}
	})
	t.Run("gives up after the configured attempts", func(t *testing.T) {
		calls := 0
		err := testClient(t, WithAttempts(4)).retry(context.Background(), func() error { calls++; return again })
		if !errors.Is(err, again.error) || calls != 4 || !strings.Contains(err.Error(), "giving up after 4 attempts") {
			t.Fatalf("%v after %d calls", err, calls)
		}
	})
	t.Run("a cancelled context ends the wait", func(t *testing.T) {
		cause := errors.New("volume unpublished")
		ctx, cancel := context.WithCancelCause(context.Background())
		calls := 0
		start := time.Now()
		err := testClient(t).retry(ctx, func() error {
			calls++
			cancel(cause)
			return status(503, time.Hour)
		})
		if !errors.Is(err, cause) || calls != 1 || time.Since(start) > 5*time.Second {
			t.Fatalf("%v after %d calls and %s", err, calls, time.Since(start))
		}
	})
}

func TestExpired(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	c := testClient(t)
	c.now = func() time.Time { return now }
	for name, tt := range map[string]struct {
		expires time.Time
		want    bool
	}{
		"no expiry":         {time.Time{}, false},
		"an hour left":      {now.Add(time.Hour), false},
		"six seconds left":  {now.Add(6 * time.Second), false},
		"five seconds left": {now.Add(5 * time.Second), true},
		"just passed":       {now.Add(-time.Second), true},
	} {
		if got := c.expired(Action{Expires: tt.expires}); got != tt.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}
