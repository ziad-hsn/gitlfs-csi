// Package settings is what a volume says about itself: which repository, and what of it.
//
// An inline volume and a PersistentVolume carry the settings as volume attributes under the
// names below. A PersistentVolumeClaim carries them as annotations: the same names after
// AnnotationPrefix.
package settings

import (
	"fmt"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/git"
)

// AnnotationPrefix starts the keys of the annotations in which a claim carries its settings.
const AnnotationPrefix = "gitlfs-csi.ziad-hsn.github.io/"

// The names of the settings.
const (
	// Repository is the http or https URL of the Git repository.
	Repository = "repository"
	// Commit, Branch and Tag say what the volume shows: one of them, or a commit together with
	// the branch it has to be on.
	Commit = "commit"
	Branch = "branch"
	Tag    = "tag"
	// LFSURL is the LFS endpoint, for a repository that does not name it itself.
	LFSURL = "lfs-url"
	// NoProgress is how long the clone may make no progress, as a duration such as 10m.
	NoProgress = "no-progress-timeout"
)

// Names lists the names of the settings.
var Names = []string{Repository, Commit, Branch, Tag, LFSURL, NoProgress}

// Settings are the checked settings of one volume.
type Settings struct {
	// Repository is the URL of the Git repository.
	Repository string
	// Commit, Branch and Tag say what the volume shows; see git.Request.
	Commit, Branch, Tag string
	// LFSURL is the LFS endpoint, or empty when the repository names it.
	LFSURL string
	// NoProgress is how long the clone may make no progress, or zero for the driver's own time.
	NoProgress time.Duration
}

// Parse checks the settings in values, which maps the names above to what the author of the
// volume wrote. It does not look at other entries. The errors name the setting they are about.
func Parse(values map[string]string) (Settings, error) {
	s := Settings{
		Repository: values[Repository],
		Commit:     values[Commit],
		Branch:     values[Branch],
		Tag:        values[Tag],
		LFSURL:     values[LFSURL],
	}
	if s.Repository == "" {
		return s, fmt.Errorf("%q is required: the URL of the Git repository", Repository)
	}
	if value, set := values[NoProgress]; set {
		d, err := time.ParseDuration(value)
		if err != nil {
			return s, fmt.Errorf("%q: %q is not a duration such as 90s or 10m", NoProgress, value)
		}
		if d <= 0 {
			return s, fmt.Errorf("%q: %q is not more than zero", NoProgress, value)
		}
		s.NoProgress = d
	}
	// The clone would refuse the same values later; here the answer comes at once.
	if err := s.Request().Validate(); err != nil {
		return s, err
	}
	return s, nil
}

// Request returns the settings as the part of a clone request that says what to clone.
func (s Settings) Request() git.Request {
	return git.Request{URL: s.Repository, Commit: s.Commit, Branch: s.Branch, Tag: s.Tag, LFSURL: s.LFSURL, NoProgress: s.NoProgress}
}

// What names what the volume shows, for an event or a log line.
func (s Settings) What() string {
	switch {
	case s.Tag != "":
		return "tag " + s.Tag
	case s.Commit == "":
		return "branch " + s.Branch
	case s.Branch != "":
		return "commit " + s.Commit + " of branch " + s.Branch
	}
	return "commit " + s.Commit
}

// Attributes returns the settings as volume attributes. Parse reads them back.
func (s Settings) Attributes() map[string]string {
	attributes := map[string]string{Repository: s.Repository}
	for name, value := range map[string]string{Commit: s.Commit, Branch: s.Branch, Tag: s.Tag, LFSURL: s.LFSURL} {
		if value != "" {
			attributes[name] = value
		}
	}
	if s.NoProgress != 0 {
		attributes[NoProgress] = s.NoProgress.String()
	}
	return attributes
}
