package transport

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

// StatusError is an answer whose HTTP status is not the one the request needs.
type StatusError struct {
	// Op names the request, for example "info/refs" or "batch".
	Op string
	// StatusCode is the HTTP status code.
	StatusCode int
	// Status is the HTTP status line text.
	Status string
	// Challenge is the LFS-Authenticate or WWW-Authenticate header of a 401 answer, if any.
	Challenge string
	// Message is the start of the response body, printable characters only.
	Message string
	// RetryAfter is the wait the server asked for in a Retry-After header; zero when it sent
	// none.
	RetryAfter time.Duration
}

func (e *StatusError) Error() string {
	s := fmt.Sprintf("%s: server answered %s", e.Op, e.Status)
	if e.Challenge != "" {
		s += fmt.Sprintf(" (authentication: %s)", e.Challenge)
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// StatusErrorFrom describes resp as a StatusError. It reads the start of the body and leaves
// closing it to the caller.
func StatusErrorFrom(op string, resp *http.Response) *StatusError {
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	e := &StatusError{
		Op:         op,
		StatusCode: resp.StatusCode,
		Status:     resp.Status,
		Message:    Printable(snippet, 256),
		RetryAfter: retryAfter(resp.Header.Get("Retry-After"), time.Now()),
	}
	if resp.StatusCode == http.StatusUnauthorized {
		challenge := resp.Header.Get("LFS-Authenticate")
		if challenge == "" {
			challenge = resp.Header.Get("WWW-Authenticate")
		}
		e.Challenge = Printable([]byte(challenge), 200)
	}
	return e
}

// retryAfter parses a Retry-After header: a number of seconds or an HTTP date. It returns zero
// for an absent, malformed or past value.
func retryAfter(value string, now time.Time) time.Duration {
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(value, 10, 32); err == nil {
		if seconds < 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	at, err := http.ParseTime(value)
	if err != nil || !at.After(now) {
		return 0
	}
	return at.Sub(now)
}
