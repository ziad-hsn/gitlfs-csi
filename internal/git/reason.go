package git

import (
	"regexp"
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
)

var noRepository = regexp.MustCompile(`fatal: repository '[^']*' not found`)

// Reason sorts the failure by git's message.
func (e *Error) Reason() Reason {
	has := func(texts ...string) bool {
		for _, t := range texts {
			if strings.Contains(e.Stderr, t) {
				return true
			}
		}
		return false
	}
	switch {
	case has("Authentication failed for ", "could not read Username for ", "could not read Password for "):
		return ReasonCredential
	case noRepository.MatchString(e.Stderr):
		return ReasonNoRepository
	case has("not our ref "):
		return ReasonNoCommit
	case has("Could not resolve host: ", "Failed to connect to ", "Operation too slow. "):
		return ReasonUnreachable
	case has("external filter 'git-lfs filter-process' failed", "Smudge error: "):
		return ReasonLFS
	}
	return ReasonUnknown
}
