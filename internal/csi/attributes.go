// Package csi holds the CSI node and identity services and the contract for what a volume says
// about itself.
package csi

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/ziad-hsn/gitlfs-csi/internal/git"
)

// What the author of a volume sets, as volume attributes.
const (
	// attrRepository is the http or https URL of the Git repository.
	attrRepository = "repository"
	// attrCommit, attrBranch and attrTag say what the volume shows: one of them, or a commit
	// together with the branch it has to be on.
	attrCommit = "commit"
	attrBranch = "branch"
	attrTag    = "tag"
	// attrLFSURL is the LFS endpoint, for a repository that does not name it itself.
	attrLFSURL = "lfs-url"
	// attrNoProgress is how long the clone may make no progress, as a duration such as 10m.
	attrNoProgress = "no-progress-timeout"
)

// What the kubelet adds about the pod when the CSIDriver object sets podInfoOnMount.
const (
	ctxPodName = "csi.storage.k8s.io/pod.name"
	ctxPodNS   = "csi.storage.k8s.io/pod.namespace"
	ctxPodUID  = "csi.storage.k8s.io/pod.uid"
	ctxSAName  = "csi.storage.k8s.io/serviceAccount.name"
)

var (
	// authorKeys are the keys a volume's author may set.
	authorKeys = []string{attrRepository, attrCommit, attrBranch, attrTag, attrLFSURL, attrNoProgress}
	// systemPrefixes start the keys that the kubelet and the provisioner add to a volume's
	// context. New versions of both add keys, so those the driver does not read are passed over.
	systemPrefixes = []string{"csi.storage.k8s.io/", "storage.kubernetes.io/"}
	uidPattern     = regexp.MustCompile(`^[0-9a-fA-F-]{1,64}$`)
)

// volumeAttributes is the checked volume context of one publish call.
type volumeAttributes struct {
	// Repository is the URL of the Git repository.
	Repository string
	// Commit, Branch and Tag say what the volume shows; see git.Request.
	Commit, Branch, Tag string
	// LFSURL is the LFS endpoint, or empty when the repository names it.
	LFSURL string
	// NoProgress is how long the clone may make no progress, or zero for the driver's own time.
	NoProgress time.Duration
	// PodNamespace, PodName and PodUID say which pod the volume is for, and ServiceAccount is the
	// ServiceAccount the pod runs as.
	PodNamespace   string
	PodName        string
	PodUID         string
	ServiceAccount string
}

// what names what the volume shows, for an event or a log line.
func (a volumeAttributes) what() string {
	switch {
	case a.Tag != "":
		return "tag " + a.Tag
	case a.Commit == "":
		return "branch " + a.Branch
	case a.Branch != "":
		return "commit " + a.Commit + " of branch " + a.Branch
	}
	return "commit " + a.Commit
}

// parseVolumeAttributes checks the volume context of a NodePublishVolume request. Anything
// outside the contract is an error: a key the author may not set, a missing key, a value that
// is not what its key takes.
func parseVolumeAttributes(volumeContext map[string]string) (volumeAttributes, error) {
	var a volumeAttributes

	var unknown []string
	for key := range volumeContext {
		if slices.Contains(authorKeys, key) || slices.ContainsFunc(systemPrefixes, func(p string) bool { return strings.HasPrefix(key, p) }) {
			continue
		}
		unknown = append(unknown, key)
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return a, fmt.Errorf("unknown volume attributes: %s (the driver takes %s)", strings.Join(unknown, ", "), strings.Join(authorKeys, ", "))
	}

	a.Repository = volumeContext[attrRepository]
	if a.Repository == "" {
		return a, fmt.Errorf("volume attribute %q is required: the URL of the Git repository", attrRepository)
	}
	a.Commit, a.Branch, a.Tag = volumeContext[attrCommit], volumeContext[attrBranch], volumeContext[attrTag]
	a.LFSURL = volumeContext[attrLFSURL]
	if value, set := volumeContext[attrNoProgress]; set {
		d, err := time.ParseDuration(value)
		if err != nil {
			return a, fmt.Errorf("volume attribute %q: %q is not a duration such as 90s or 10m", attrNoProgress, value)
		}
		if d <= 0 {
			return a, fmt.Errorf("volume attribute %q: %q is not more than zero", attrNoProgress, value)
		}
		a.NoProgress = d
	}
	// The clone would refuse the same values later; here the answer comes at once.
	request := git.Request{URL: a.Repository, Commit: a.Commit, Branch: a.Branch, Tag: a.Tag, LFSURL: a.LFSURL, NoProgress: a.NoProgress}
	if err := request.Validate(); err != nil {
		return a, fmt.Errorf("volume attributes: %w", err)
	}

	a.PodNamespace = volumeContext[ctxPodNS]
	if a.PodNamespace == "" {
		return a, fmt.Errorf("%s is required: the CSIDriver object must set podInfoOnMount", ctxPodNS)
	}
	if len(validation.IsDNS1123Label(a.PodNamespace)) > 0 {
		return a, fmt.Errorf("%s: %q is not a valid namespace name", ctxPodNS, a.PodNamespace)
	}
	a.ServiceAccount = volumeContext[ctxSAName]
	if a.ServiceAccount == "" {
		return a, fmt.Errorf("%s is required: the CSIDriver object must set podInfoOnMount", ctxSAName)
	}
	if len(validation.IsDNS1123Subdomain(a.ServiceAccount)) > 0 {
		return a, fmt.Errorf("%s: %q is not a valid ServiceAccount name", ctxSAName, a.ServiceAccount)
	}
	a.PodName = volumeContext[ctxPodName]
	if a.PodName != "" && len(validation.IsDNS1123Subdomain(a.PodName)) > 0 {
		return a, fmt.Errorf("%s: %q is not a valid pod name", ctxPodName, a.PodName)
	}
	a.PodUID = volumeContext[ctxPodUID]
	if a.PodUID != "" && !uidPattern.MatchString(a.PodUID) {
		return a, fmt.Errorf("%s: %q is not a valid uid", ctxPodUID, a.PodUID)
	}
	return a, nil
}
