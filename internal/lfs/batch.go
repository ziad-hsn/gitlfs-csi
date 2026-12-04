package lfs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

const (
	mediaType = "application/vnd.git-lfs+json"
	// maxBatchResponse bounds a batch response. A response carries one URL and a few headers per
	// object; signed URLs run to a kilobyte or two.
	maxBatchResponse = 4 << 20
	// maxExpiresIn is the largest expires_in the API allows, in seconds.
	maxExpiresIn = math.MaxInt32
)

// Object names one LFS object by the two values of its pointer.
type Object struct {
	// OID is the lower-case hex SHA-256 of the content.
	OID string
	// Size is the content's size in bytes.
	Size int64
}

// Action is the server's instruction for downloading one object.
type Action struct {
	Object
	// Href is the URL to GET.
	Href string
	// Header holds the headers the server wants on that request.
	Header map[string]string
	// Authenticated reports that the server considers Href and Header sufficient, so the request
	// needs no credentials added.
	Authenticated bool
	// Expires is when the action stops being valid. It is zero when the server gave no expiry.
	Expires time.Time
}

// ObjectError is the server's refusal of one object in a batch response.
type ObjectError struct {
	OID string
	// Code follows HTTP status codes: 404 when the server does not have the object, 410 when it
	// was removed.
	Code    int
	Message string
}

func (e *ObjectError) Error() string {
	return fmt.Sprintf("LFS object %s: server answered %d: %s", e.OID, e.Code, e.Message)
}

// batch asks the server how to download objects and returns one action per object, in the order
// given. Each object must be listed once. An object the server refuses fails the whole call with
// an ObjectError; a status other than 200 fails it with a transport.StatusError.
func (c *Client) batch(ctx context.Context, objects []Object) ([]Action, error) {
	if err := validateObjects(objects); err != nil {
		return nil, err
	}
	actions := make([]Action, 0, len(objects))
	for chunk := range slices.Chunk(objects, c.batchSize) {
		got, err := c.batchChunk(ctx, chunk)
		if err != nil {
			return nil, err
		}
		actions = append(actions, got...)
	}
	return actions, nil
}

func validateObjects(objects []Object) error {
	seen := make(map[string]struct{}, len(objects))
	for _, o := range objects {
		if !validOID(o.OID) {
			return fmt.Errorf("LFS object id %q is not 64 lower-case hex characters", o.OID)
		}
		if o.Size < 0 {
			return fmt.Errorf("LFS object %s has negative size %d", o.OID, o.Size)
		}
		if _, dup := seen[o.OID]; dup {
			return fmt.Errorf("LFS object %s is listed twice", o.OID)
		}
		seen[o.OID] = struct{}{}
	}
	return nil
}

func validOID(oid string) bool {
	if len(oid) != 64 {
		return false
	}
	for i := 0; i < len(oid); i++ {
		if !isLowerHex(oid[i]) {
			return false
		}
	}
	return true
}

type batchRequest struct {
	Operation string        `json:"operation"`
	Transfers []string      `json:"transfers"`
	Objects   []batchObject `json:"objects"`
	HashAlgo  string        `json:"hash_algo"`
}

type batchObject struct {
	OID  string `json:"oid"`
	Size int64  `json:"size"`
}

// encodeBatchRequest builds the body of a download request. It names no ref: the driver mounts a
// commit, which may belong to no branch, and the API treats the ref as optional.
func encodeBatchRequest(objects []Object) ([]byte, error) {
	req := batchRequest{Operation: "download", Transfers: []string{"basic"}, HashAlgo: "sha256"}
	for _, o := range objects {
		req.Objects = append(req.Objects, batchObject(o))
	}
	return json.Marshal(req)
}

func (c *Client) batchChunk(ctx context.Context, objects []Object) ([]Action, error) {
	const op = "batch"
	body, err := encodeBatchRequest(objects)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+"/objects/batch", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, transport.WithoutURL(err))
	}
	req.Header.Set("User-Agent", transport.UserAgent)
	req.Header.Set("Accept", mediaType)
	req.Header.Set("Content-Type", mediaType)
	if !c.creds.IsZero() {
		req.SetBasicAuth(c.creds.Username, c.creds.Password)
	}

	resp, err := transport.Do(c.api, req, c.timeouts)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, transport.StatusErrorFrom(op, resp)
	}
	if got, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); got != mediaType {
		return nil, protocolErrorf("%s: Content-Type is %q, want %q", op, got, mediaType)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBatchResponse+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if len(raw) > maxBatchResponse {
		return nil, protocolErrorf("%s: response is larger than %d bytes", op, maxBatchResponse)
	}
	return parseBatchResponse(raw, objects, c.now())
}

type batchResponse struct {
	Transfer string `json:"transfer"`
	HashAlgo string `json:"hash_algo"`
	Objects  []struct {
		OID           string `json:"oid"`
		Size          int64  `json:"size"`
		Authenticated bool   `json:"authenticated"`
		Error         *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Actions struct {
			Download *struct {
				Href      string            `json:"href"`
				Header    map[string]string `json:"header"`
				ExpiresIn *int64            `json:"expires_in"`
				ExpiresAt string            `json:"expires_at"`
			} `json:"download"`
		} `json:"actions"`
	} `json:"objects"`
}

// parseBatchResponse checks a 200 response against the request and returns the actions in the
// order of requested. now is the time the response arrived; expires_in counts from it. Error
// texts leave out hrefs, which may be signed.
func parseBatchResponse(raw []byte, requested []Object, now time.Time) ([]Action, error) {
	const op = "batch"
	var resp batchResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, protocolErrorf("%s: response is not the expected JSON", op)
	}
	if resp.Transfer != "" && resp.Transfer != "basic" {
		return nil, protocolErrorf("%s: server chose transfer %q, only basic was offered", op, transport.Printable([]byte(resp.Transfer), 40))
	}
	if resp.HashAlgo != "" && resp.HashAlgo != "sha256" {
		return nil, protocolErrorf("%s: server uses hash algorithm %q, only sha256 is supported", op, transport.Printable([]byte(resp.HashAlgo), 40))
	}

	index := make(map[string]int, len(requested))
	for i, o := range requested {
		index[o.OID] = i
	}
	actions := make([]Action, len(requested))
	refusals := make([]*ObjectError, len(requested))
	answered := make([]bool, len(requested))
	for _, o := range resp.Objects {
		i, ok := index[o.OID]
		if !ok {
			return nil, protocolErrorf("%s: response names object %q, which was not requested", op, transport.Printable([]byte(o.OID), 64))
		}
		if answered[i] {
			return nil, protocolErrorf("%s: response names object %s twice", op, o.OID)
		}
		answered[i] = true
		if o.Error != nil {
			refusals[i] = &ObjectError{OID: o.OID, Code: o.Error.Code, Message: transport.Printable([]byte(o.Error.Message), 256)}
			continue
		}
		if o.Size != requested[i].Size {
			return nil, protocolErrorf("%s: object %s is %d bytes on the server, %d in the pointer", op, o.OID, o.Size, requested[i].Size)
		}
		dl := o.Actions.Download
		if dl == nil {
			return nil, protocolErrorf("%s: object %s has neither a download action nor an error", op, o.OID)
		}
		if err := checkHref(dl.Href); err != nil {
			return nil, protocolErrorf("%s: object %s: download href %v", op, o.OID, err)
		}
		expires, err := expiry(dl.ExpiresIn, dl.ExpiresAt, now)
		if err != nil {
			return nil, protocolErrorf("%s: object %s: %v", op, o.OID, err)
		}
		actions[i] = Action{Object: requested[i], Href: dl.Href, Header: dl.Header, Authenticated: o.Authenticated, Expires: expires}
	}
	for i, o := range requested {
		if !answered[i] {
			return nil, protocolErrorf("%s: response has no entry for object %s", op, o.OID)
		}
		if refusals[i] != nil {
			return nil, refusals[i]
		}
	}
	return actions, nil
}

// checkHref requires an absolute http or https URL with a host. Its errors do not contain the
// URL.
func checkHref(href string) error {
	u, err := url.Parse(href)
	switch {
	case err != nil:
		return fmt.Errorf("does not parse")
	case u.Scheme != "http" && u.Scheme != "https":
		return fmt.Errorf("has scheme %q, want http or https", transport.Printable([]byte(u.Scheme), 20))
	case u.Hostname() == "":
		return fmt.Errorf("has no host")
	}
	return nil
}

// expiry turns an action's expires_in and expires_at into a time. expires_in wins when both are
// set, as the API says. The zero time means the action does not expire.
func expiry(expiresIn *int64, expiresAt string, now time.Time) (time.Time, error) {
	if expiresIn != nil {
		if *expiresIn > maxExpiresIn || *expiresIn < -maxExpiresIn {
			return time.Time{}, fmt.Errorf("expires_in %d is out of range", *expiresIn)
		}
		return now.Add(time.Duration(*expiresIn) * time.Second), nil
	}
	if expiresAt == "" {
		return time.Time{}, nil
	}
	at, err := time.Parse(time.RFC3339, expiresAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("expires_at %q is not an RFC 3339 time", transport.Printable([]byte(expiresAt), 40))
	}
	return at, nil
}
