package settings

import (
	"maps"
	"strings"
	"testing"
	"time"
)

const (
	commit = "0123456789abcdef0123456789abcdef01234567"
	url    = "https://git.example.test/team/project.git"
)

// What Parse accepts comes back from Attributes in a form that Parse reads to the same
// settings.
func TestAttributesAreReadBack(t *testing.T) {
	for name, values := range map[string]map[string]string{
		"commit":            {Repository: url, Commit: commit},
		"branch":            {Repository: url, Branch: "release/1.x"},
		"tag":               {Repository: url, Tag: "v1.0.0"},
		"commit and branch": {Repository: url, Commit: commit, Branch: "main"},
		"everything":        {Repository: url, Commit: commit, LFSURL: "https://lfs.example.test/store", NoProgress: "90s"},
		"a time in minutes": {Repository: url, Commit: commit, NoProgress: "10m"},
	} {
		t.Run(name, func(t *testing.T) {
			// Entries that are no settings are not looked at.
			withOthers := maps.Clone(values)
			withOthers["csi.storage.k8s.io/pod.name"] = "reader-0"
			first, err := Parse(withOthers)
			if err != nil {
				t.Fatal(err)
			}
			attributes := first.Attributes()
			for key := range attributes {
				if _, written := values[key]; !written {
					t.Errorf("attribute %q was not among the settings", key)
				}
			}
			second, err := Parse(attributes)
			if err != nil || second != first {
				t.Fatalf("read back %+v, %v; want %+v", second, err, first)
			}
		})
	}
}

func TestParseRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		values map[string]string
		want   string
	}{
		"no repository":       {map[string]string{Commit: commit}, `"repository" is required`},
		"nothing to show":     {map[string]string{Repository: url}, "one of commit, branch and tag"},
		"a tag with a commit": {map[string]string{Repository: url, Commit: commit, Tag: "v1.0.0"}, "a tag cannot be combined"},
		"a time of zero":      {map[string]string{Repository: url, Commit: commit, NoProgress: "0s"}, `"no-progress-timeout": "0s" is not more than zero`},
		"a time in words":     {map[string]string{Repository: url, Commit: commit, NoProgress: "soon"}, `"no-progress-timeout": "soon" is not a duration`},
		"another transport":   {map[string]string{Repository: "ssh://git.example.test/team/project.git", Commit: commit}, "http:// or https://"},
	} {
		if _, err := Parse(tc.values); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want an error with %q, got %v", name, tc.want, err)
		}
	}
}

func TestWhat(t *testing.T) {
	for want, s := range map[string]Settings{
		"commit " + commit:                     {Commit: commit},
		"branch main":                          {Branch: "main"},
		"tag v1.0.0":                           {Tag: "v1.0.0"},
		"commit " + commit + " of branch main": {Commit: commit, Branch: "main"},
	} {
		if got := s.What(); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	if got := (Settings{Repository: url, Commit: commit, NoProgress: 90 * time.Second}).Attributes()[NoProgress]; got != "1m30s" {
		t.Errorf("the time is written as %q", got)
	}
}
