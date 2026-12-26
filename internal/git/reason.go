package git

import (
	"regexp"
	"strconv"
	"strings"
)

// Reason is why a git command failed, as far as the message git printed tells.
type Reason int

// The reasons a failed command is sorted into. Each belongs to messages that git 2.53 and
// git-lfs 3.7 were seen to print, with LC_ALL=C.
const (
	// ReasonUnknown is a failure whose message is none of the known ones.
	ReasonUnknown Reason = iota
	// ReasonCredential: the server refused the credential, or it wanted one and none was given.
	ReasonCredential
	// ReasonNoRepository: the server has no repository at the URL, or does not show it.
	ReasonNoRepository
	// ReasonNoCommit: the repository does not have the commit.
	ReasonNoCommit
	// ReasonUnreachable: the server could not be found or connected to, or stopped sending.
	ReasonUnreachable
	// ReasonLFS: git-lfs could not fetch a file stored in LFS.
	ReasonLFS
	// ReasonForbidden: the server answered HTTP 403: it refuses the request, with the credential
	// it got or without one.
	ReasonForbidden
	// ReasonServer: the server answered with a status that says it cannot serve the request now:
	// HTTP 429, or one from 500 on. HTTPStatus has the status.
	ReasonServer
	// ReasonCertificate: the TLS certificate of the server was not accepted.
	ReasonCertificate
)

var (
	noRepository = regexp.MustCompile(`fatal: repository '[^']*' not found`)
	httpStatus   = regexp.MustCompile(`The requested URL returned error: ([0-9]{3})\b`)
)

// own returns what git and git-lfs said themselves: their output without the lines that git
// passes on from the server, which begin with "remote:".
func (e *Error) own() string {
	var b strings.Builder
	for line := range strings.Lines(e.Stderr) {
		if !strings.HasPrefix(line, "remote:") {
			b.WriteString(line)
		}
	}
	return b.String()
}

// HTTPStatus returns the HTTP status that git says the server answered with, or 0 when git
// names none.
func (e *Error) HTTPStatus() int {
	m := httpStatus.FindStringSubmatch(e.own())
	if m == nil {
		return 0
	}
	status, _ := strconv.Atoi(m[1])
	return status
}

// Reason sorts the failure by git's message.
func (e *Error) Reason() Reason {
	said := e.own()
	has := func(texts ...string) bool {
		for _, t := range texts {
			if strings.Contains(said, t) {
				return true
			}
		}
		return false
	}
	switch status := e.HTTPStatus(); {
	case has("Authentication failed for ", "could not read Username for ", "could not read Password for "):
		return ReasonCredential
	case noRepository.MatchString(said), has("not valid: is this a git repository?"):
		return ReasonNoRepository
	case has("not our ref "):
		return ReasonNoCommit
	case status == 403:
		return ReasonForbidden
	case status == 429 || status >= 500:
		return ReasonServer
	case has("SSL certificate verification failed", "certificate subject name"):
		return ReasonCertificate
	case has("Could not resolve host: ", "Failed to connect to ", "Operation too slow. "):
		return ReasonUnreachable
	case has("external filter 'git-lfs filter-process' failed", "Smudge error: "):
		return ReasonLFS
	}
	return ReasonUnknown
}
