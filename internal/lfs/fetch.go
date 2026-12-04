package lfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// Defaults of the reference client.
const (
	// DefaultConcurrency is the number of objects downloaded at the same time.
	DefaultConcurrency = 8
	// DefaultAttempts is the number of tries per object and per batch request.
	DefaultAttempts = 8
)

const (
	// The wait before a retry doubles from retryBaseDelay up to retryMaxDelay. A Retry-After
	// header replaces it and is not capped.
	retryBaseDelay = 250 * time.Millisecond
	retryMaxDelay  = 10 * time.Second
	// expiryMargin: an action this close to its expiry is not started.
	expiryMargin = 5 * time.Second
)

// Sink is where downloaded objects go.
type Sink interface {
	// Lock gives the caller the sole right to download an object and returns the function that
	// gives it up. A sink that several fetches share uses it so that no two of them write the
	// same partial file; the one that waited then finds the object with Has.
	Lock(ctx context.Context, oid string) (unlock func(), err error)
	// Has reports whether the sink already holds the complete object.
	Has(oid string) bool
	// PartialPath returns the path of the file that collects an object's content while it
	// downloads. The file outlives a failed attempt, and a later one continues it.
	PartialPath(oid string) string
	// Complete is called once the partial file holds the whole object and its SHA-256 has been
	// checked.
	Complete(oid string) error
}

// Progress receives what a client downloads. Its methods are called from several goroutines at
// the same time.
type Progress interface {
	// Received is called for each piece of an object's content that has arrived and been
	// written.
	Received(bytes int)
	// Downloaded is called for each object whose download is complete and verified.
	Downloaded()
}

// noProgress is the Progress of a client that reports to nobody.
type noProgress struct{}

func (noProgress) Received(int) {}
func (noProgress) Downloaded()  {}

// progressWriter passes the size of what is written to it on to a Progress.
type progressWriter struct{ progress Progress }

func (w progressWriter) Write(p []byte) (int, error) {
	w.progress.Received(len(p))
	return len(p), nil
}

// Fetch makes sink hold objects. It asks the server about every one of them, including those
// the sink already has: a sink may be shared between repositories, and the server's answer is
// what entitles this one to an object. Only the missing objects are downloaded, several at a
// time.
//
// A failed request is tried again when another try can succeed: a network error, a timeout, or
// a status of 408, 429 or 5xx. An action that has reached its expiry is replaced by a new batch
// request before it is used. The first object that is refused or cannot be downloaded ends the
// fetch, and its error names the object.
func (c *Client) Fetch(ctx context.Context, objects []Object, sink Sink) error {
	if err := validateObjects(objects); err != nil {
		return err
	}
	var actions []Action
	err := c.retry(ctx, func() (err error) {
		actions, err = c.batch(ctx, objects)
		return err
	})
	if err != nil {
		return err
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(c.concurrency)
	for _, a := range actions {
		if gctx.Err() != nil {
			// A download failed or the caller gave up; start no more.
			break
		}
		if sink.Has(a.OID) {
			continue
		}
		g.Go(func() error { return c.fetchObject(gctx, a, sink) })
	}
	if err := g.Wait(); err != nil {
		return err
	}
	// Nil unless the caller's context ended before every object was started.
	return context.Cause(ctx)
}

// fetchObject downloads one object, retrying and renewing its action as needed.
func (c *Client) fetchObject(ctx context.Context, a Action, sink Sink) error {
	unlock, err := sink.Lock(ctx, a.OID)
	if err != nil {
		return fmt.Errorf("LFS object %s: %w", a.OID, err)
	}
	defer unlock()
	if sink.Has(a.OID) {
		// Another fetch downloaded it while this one waited for the lock.
		return nil
	}
	partial := sink.PartialPath(a.OID)
	err = c.retry(ctx, func() error {
		if c.expired(a) {
			renewed, err := c.batch(ctx, []Object{a.Object})
			if err != nil {
				return err
			}
			a = renewed[0]
		}
		err := c.download(ctx, a, partial)
		if se, ok := errors.AsType[*transport.StatusError](err); ok && c.expired(a) && (se.StatusCode == http.StatusUnauthorized || se.StatusCode == http.StatusForbidden) {
			// The action ran out during the request. The next try asks for a new one.
			return retryNow{err}
		}
		return err
	})
	if err != nil {
		return err
	}
	if err := sink.Complete(a.OID); err != nil {
		return fmt.Errorf("LFS object %s: %w", a.OID, err)
	}
	c.progress.Downloaded()
	return nil
}

// expired reports whether an action has reached its expiry or is within expiryMargin of it.
func (c *Client) expired(a Action) bool {
	return !a.Expires.IsZero() && !c.now().Add(expiryMargin).Before(a.Expires)
}

// retryNow marks an error as worth another try without a wait.
type retryNow struct{ error }

func (e retryNow) Unwrap() error { return e.error }

// retry calls try until it succeeds, fails for good, or has been called c.attempts times.
func (c *Client) retry(ctx context.Context, try func() error) error {
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		err := try()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		wait, again := retryDelay(err, attempt)
		if !again {
			return err
		}
		if attempt == c.attempts {
			return fmt.Errorf("giving up after %d attempts: %w", attempt, err)
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return context.Cause(ctx)
		}
	}
}

// retryDelay reports whether another try can succeed after err and how long to wait first.
// attempt counts from 1.
func retryDelay(err error, attempt int) (time.Duration, bool) {
	if _, ok := errors.AsType[retryNow](err); ok {
		return 0, true
	}
	backoff := retryMaxDelay
	if shift := attempt - 1; shift < 16 && retryBaseDelay<<shift < retryMaxDelay {
		backoff = retryBaseDelay << shift
	}
	if se, ok := errors.AsType[*transport.StatusError](err); ok {
		switch se.StatusCode {
		case http.StatusRequestTimeout, http.StatusTooManyRequests,
			http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			if se.RetryAfter > 0 {
				return se.RetryAfter, true
			}
			return backoff, true
		}
		return 0, false
	}
	// An error from the partial file (a full disk, a read-only store) does not go away. It is
	// checked before net.Error because the system error inside it satisfies that interface too.
	if _, ok := errors.AsType[*fs.PathError](err); ok {
		return 0, false
	}
	if errors.Is(err, transport.ErrActivityTimeout) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return backoff, true
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return backoff, true
	}
	return 0, false
}
