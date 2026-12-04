// Package lfs is the Git LFS client: pointer handling, batch API and basic transfer.
package lfs

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// MaxPointerSize is the exclusive upper bound on the size of a pointer file (spec: "less than
// 1024 bytes in size, including any pointer extension lines").
const MaxPointerSize = 1024

// Pointer-file version URLs defined by the specification. The second is the pre-release URL that
// readers accept.
const (
	versionV1     = "https://git-lfs.github.com/spec/v1"
	versionHawser = "https://hawser.github.com/spec/v1"
)

// Version URL prefixes that identify a blob as an attempted LFS pointer. A blob whose first line
// has one of these prefixes but is not an exactly valid pointer is an error, not a plain file.
const (
	versionLinePrefix = "version "
	specPrefixGitLFS  = "https://git-lfs.github.com/spec/"
	specPrefixHawser  = "https://hawser.github.com/spec/"
)

// errInvalidPointer is wrapped by every error ParsePointer returns for a blob that claims to be
// a pointer but violates the specification.
var errInvalidPointer = errors.New("invalid LFS pointer")

// Pointer is what a Git LFS pointer file says about its object. Lines other than version, oid
// and size are checked like the rest and not kept.
type Pointer struct {
	// OID is the lower-case hex SHA-256 of the object, without the "sha256:" prefix.
	OID string
	// Size is the object size in bytes.
	Size int64
}

// LooksLikePointer reports whether data begins with a line that names an LFS pointer spec
// version. It does not validate the rest.
func LooksLikePointer(data []byte) bool {
	if len(data) == 0 || len(data) >= MaxPointerSize {
		return false
	}
	first, _, _ := strings.Cut(string(data), "\n")
	v, ok := strings.CutPrefix(first, versionLinePrefix)
	if !ok {
		return false
	}
	return strings.HasPrefix(v, specPrefixGitLFS) || strings.HasPrefix(v, specPrefixHawser)
}

// ParsePointer parses data as a pointer file, enforcing the specification exactly: UTF-8 only,
// "{key} {value}\n" lines with one space, keys of [a-z0-9.-], version first, remaining keys
// strictly ascending, a known version URL, a lower-case hex sha256 oid, a canonical decimal size,
// and fewer than 1024 bytes in total. There is exactly one valid encoding of a pointer.
func ParsePointer(data []byte) (*Pointer, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: empty content (an empty file is its own pointer)", errInvalidPointer)
	}
	if len(data) >= MaxPointerSize {
		return nil, fmt.Errorf("%w: %d bytes, must be fewer than %d", errInvalidPointer, len(data), MaxPointerSize)
	}
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("%w: not valid UTF-8", errInvalidPointer)
	}
	text := string(data)
	if !strings.HasSuffix(text, "\n") {
		return nil, fmt.Errorf("%w: missing trailing newline", errInvalidPointer)
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")

	var (
		p       Pointer
		haveOID bool
		haveSz  bool
		prevKey string
	)
	for i, line := range lines {
		key, value, ok := strings.Cut(line, " ")
		if !ok {
			return nil, fmt.Errorf("%w: line %d has no key/value separator", errInvalidPointer, i+1)
		}
		if !validKey(key) {
			return nil, fmt.Errorf("%w: line %d: key %q has characters outside [a-z0-9.-]", errInvalidPointer, i+1, key)
		}
		if strings.HasPrefix(value, " ") || value == "" {
			return nil, fmt.Errorf("%w: line %d: value for %q must be non-empty and follow a single space", errInvalidPointer, i+1, key)
		}
		if strings.ContainsRune(value, '\r') {
			return nil, fmt.Errorf("%w: line %d: value for %q contains a carriage return", errInvalidPointer, i+1, key)
		}
		if i == 0 {
			if key != "version" {
				return nil, fmt.Errorf("%w: first key must be version, got %q", errInvalidPointer, key)
			}
			if value != versionV1 && value != versionHawser {
				return nil, fmt.Errorf("%w: unsupported version %q", errInvalidPointer, value)
			}
			continue
		}
		if key == "version" {
			return nil, fmt.Errorf("%w: line %d: duplicate version", errInvalidPointer, i+1)
		}
		if i > 1 && key <= prevKey {
			return nil, fmt.Errorf("%w: line %d: key %q is not in strictly ascending order after %q", errInvalidPointer, i+1, key, prevKey)
		}
		prevKey = key
		switch key {
		case "oid":
			oid, err := parseOID(value)
			if err != nil {
				return nil, err
			}
			p.OID, haveOID = oid, true
		case "size":
			size, err := parseSize(value)
			if err != nil {
				return nil, err
			}
			p.Size, haveSz = size, true
		}
	}
	if !haveOID {
		return nil, fmt.Errorf("%w: missing oid", errInvalidPointer)
	}
	if !haveSz {
		return nil, fmt.Errorf("%w: missing size", errInvalidPointer)
	}
	return &p, nil
}

func validKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		if !isKeyByte(k[i]) {
			return false
		}
	}
	return true
}

func isKeyByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-'
}

func isLowerHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f'
}

func parseOID(v string) (string, error) {
	hexPart, ok := strings.CutPrefix(v, "sha256:")
	if !ok {
		return "", fmt.Errorf("%w: oid %q must start with \"sha256:\" (only sha256 is supported)", errInvalidPointer, v)
	}
	if len(hexPart) != 64 {
		return "", fmt.Errorf("%w: oid has %d hex characters, want 64", errInvalidPointer, len(hexPart))
	}
	for i := 0; i < len(hexPart); i++ {
		if !isLowerHex(hexPart[i]) {
			return "", fmt.Errorf("%w: oid must be lower-case hexadecimal", errInvalidPointer)
		}
	}
	return hexPart, nil
}

func parseSize(v string) (int64, error) {
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return 0, fmt.Errorf("%w: size %q is not a non-negative decimal integer", errInvalidPointer, v)
		}
	}
	if len(v) > 1 && v[0] == '0' {
		return 0, fmt.Errorf("%w: size %q has leading zeros", errInvalidPointer, v)
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		// Only the cause is reported; strconv.NumError repeats the input.
		if ne, ok := errors.AsType[*strconv.NumError](err); ok {
			err = ne.Err
		}
		return 0, fmt.Errorf("%w: size %q: %w", errInvalidPointer, v, err)
	}
	return n, nil
}
