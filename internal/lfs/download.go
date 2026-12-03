package lfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"

	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// ErrContentMismatch is wrapped by the error for a download whose content does not have the
// SHA-256 its pointer names.
var ErrContentMismatch = errors.New("LFS object content does not match its pointer")

// download brings the file at partial to the complete content of the action's object and checks
// its SHA-256. Bytes already in the file are kept: the request asks only for the rest, and the
// file is accepted as a whole, hashed from its first byte. After an error the file stays for a
// later call to continue, except when the complete content has the wrong hash; then it is
// removed.
func (c *Client) download(ctx context.Context, a Action, partial string) (err error) {
	f, err := os.OpenFile(partial, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("download %s: %w", a.OID, err)
	}
	defer func() {
		if cerr := f.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("download %s: %w", a.OID, cerr)
		}
	}()

	h := sha256.New()
	have, err := io.Copy(h, f)
	if err != nil {
		return fmt.Errorf("download %s: reading the partial file: %w", a.OID, err)
	}
	if have > a.Size {
		// Longer than the object, so not a prefix of it.
		if err := startOver(f, h); err != nil {
			return fmt.Errorf("download %s: %w", a.OID, err)
		}
		have = 0
	}
	if have < a.Size {
		if err := c.fill(ctx, a, f, h, have); err != nil {
			return err
		}
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != a.OID {
		if rerr := os.Remove(partial); rerr != nil {
			return fmt.Errorf("%w: object %s has sha256 %s; removing the file failed: %w", ErrContentMismatch, a.OID, got, rerr)
		}
		return fmt.Errorf("%w: object %s has sha256 %s", ErrContentMismatch, a.OID, got)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("download %s: %w", a.OID, err)
	}
	return nil
}

// fill requests the object's bytes from have to the end and appends them to f, which holds the
// first have bytes and whose hash so far is in h.
func (c *Client) fill(ctx context.Context, a Action, f *os.File, h hash.Hash, have int64) error {
	for {
		resp, err := c.get(ctx, a, have)
		if err != nil {
			return err
		}
		ans, err := classify(resp, have, a.Object)
		if err != nil {
			resp.Body.Close()
			return err
		}
		if ans != answerRest && have > 0 {
			// The answer does not continue the file. have is zero from here on, so the next
			// answer cannot be answerAskAgain and the loop ends.
			if err := startOver(f, h); err != nil {
				resp.Body.Close()
				return fmt.Errorf("download %s: %w", a.OID, err)
			}
			have = 0
		}
		if ans == answerAskAgain {
			resp.Body.Close()
			continue
		}
		// The progress comes last: it counts only what reached the file.
		err = receive(resp.Body, io.MultiWriter(f, h, progressWriter{c.progress}), a.Size-have)
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("download %s: %w", a.OID, err)
		}
		return nil
	}
}

// get sends the request an action describes, asking for the bytes from have onwards.
func (c *Client) get(ctx context.Context, a Action, have int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.Href, nil)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", a.OID, transport.WithoutURL(err))
	}
	for name, value := range a.Header {
		req.Header.Set(name, value)
	}
	req.Header.Set("User-Agent", transport.UserAgent)
	// The content is stored and hashed as sent; a compressed transfer would also hide its length.
	req.Header.Set("Accept-Encoding", "identity")
	if have > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(have, 10)+"-")
	}
	if c.addCredentials(a, req) {
		req.SetBasicAuth(c.creds.Username, c.creds.Password)
	}
	resp, err := transport.Do(c.objects, req, c.timeouts)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", a.OID, err)
	}
	return resp, nil
}

// addCredentials reports whether the client's own credentials go on a download request. They do
// when the server left authentication to the client (the action is not marked authenticated and
// brings no Authorization header) and the URL is on the LFS server itself. They are never sent
// to another host.
func (c *Client) addCredentials(a Action, req *http.Request) bool {
	if c.creds.IsZero() || a.Authenticated || req.Header.Get("Authorization") != "" {
		return false
	}
	return origin(req.URL) == c.origin
}

// origin returns scheme, host and port of u, with the scheme's default port filled in.
func origin(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	return u.Scheme + "://" + u.Hostname() + ":" + port
}

// followDownload is the redirect policy for object downloads. Storage back ends are reached
// through redirects, so they are followed, with two limits: a redirect never leaves https, and
// on another host only the headers that describe the transfer are kept. The rest came from the
// action and belong to the server that issued it.
func followDownload(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return errors.New("redirect from https to http refused")
	}
	if origin(req.URL) != origin(via[0].URL) {
		for name := range req.Header {
			switch name {
			case "User-Agent", "Accept-Encoding", "Range":
			default:
				req.Header.Del(name)
			}
		}
	}
	return nil
}

type answer int

const (
	// answerRest: the body is the bytes from the requested offset to the end.
	answerRest answer = iota
	// answerWhole: the body is the whole object.
	answerWhole
	// answerAskAgain: the server cannot continue from the offset; request the whole object.
	answerAskAgain
)

// classify says what a response means for a request that asked for obj from byte have onwards.
// A status that is neither success nor a refused range is a transport.StatusError.
func classify(resp *http.Response, have int64, obj Object) (answer, error) {
	switch {
	case resp.StatusCode == http.StatusOK:
		// With have > 0 the server ignored the Range header.
		if resp.ContentLength >= 0 && resp.ContentLength != obj.Size {
			return 0, protocolErrorf("download %s: server sends %d bytes, the pointer says %d", obj.OID, resp.ContentLength, obj.Size)
		}
		return answerWhole, nil
	case resp.StatusCode == http.StatusPartialContent && have > 0:
		if r, ok := parseContentRange(resp.Header.Get("Content-Range")); ok && r.start == have && r.end == obj.Size-1 && (r.total == obj.Size || r.total == -1) {
			return answerRest, nil
		}
		return answerAskAgain, nil
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && have > 0:
		return answerAskAgain, nil
	}
	return 0, transport.StatusErrorFrom("download "+obj.OID, resp)
}

type contentRange struct {
	start, end int64
	// total is -1 when the server sent "*".
	total int64
}

var contentRangePattern = regexp.MustCompile(`^bytes (\d+)-(\d+)/(\d+|\*)$`)

func parseContentRange(value string) (contentRange, bool) {
	m := contentRangePattern.FindStringSubmatch(value)
	if m == nil {
		return contentRange{}, false
	}
	var r contentRange
	var err error
	if r.start, err = strconv.ParseInt(m[1], 10, 64); err != nil {
		return contentRange{}, false
	}
	if r.end, err = strconv.ParseInt(m[2], 10, 64); err != nil {
		return contentRange{}, false
	}
	r.total = -1
	if m[3] != "*" {
		if r.total, err = strconv.ParseInt(m[3], 10, 64); err != nil {
			return contentRange{}, false
		}
	}
	return r, true
}

// receive copies exactly want bytes from body to w. A body that ends early is
// io.ErrUnexpectedEOF; one that goes on is a protocol error.
func receive(body io.Reader, w io.Writer, want int64) error {
	n, err := io.Copy(w, io.LimitReader(body, want))
	if err != nil {
		return err
	}
	if n < want {
		return fmt.Errorf("%w: body ended after %d of %d bytes", io.ErrUnexpectedEOF, n, want)
	}
	var extra [1]byte
	if m, _ := body.Read(extra[:]); m > 0 {
		return protocolErrorf("body is longer than the %d bytes expected", want)
	}
	return nil
}

// startOver empties the partial file and its hash.
func startOver(f *os.File, h hash.Hash) error {
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	h.Reset()
	return nil
}
