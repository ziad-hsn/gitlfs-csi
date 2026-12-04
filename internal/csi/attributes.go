// Package csi holds the CSI node and identity services and the contract for volume attributes.
package csi

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// Volume attribute keys set by the pod author.
const (
	// attrRepository names an LFSRepository.
	attrRepository = "repository"
	// attrRevision is the full commit id to mount.
	attrRevision = "revision"
)

// Keys injected by the kubelet into the volume context of an inline ephemeral volume
// (the pod keys require podInfoOnMount on the CSIDriver object).
const (
	ctxEphemeral = "csi.storage.k8s.io/ephemeral"
	ctxPodName   = "csi.storage.k8s.io/pod.name"
	ctxPodNS     = "csi.storage.k8s.io/pod.namespace"
	ctxPodUID    = "csi.storage.k8s.io/pod.uid"
	ctxSAName    = "csi.storage.k8s.io/serviceAccount.name"
)

var (
	// revisionPattern is a full SHA-1 commit id in lower case. SHA-256 repositories (64 hex) are
	// not supported yet; the parser rejects them rather than guessing.
	revisionPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	// kubeletKeys are the context keys the parser accepts besides the two pod-supplied attributes.
	kubeletKeys = map[string]struct{}{
		ctxEphemeral: {}, ctxPodName: {}, ctxPodNS: {}, ctxPodUID: {}, ctxSAName: {},
	}
	uidPattern = regexp.MustCompile(`^[0-9a-fA-F-]{1,64}$`)
)

// volumeAttributes is the validated volume context of one inline ephemeral volume.
type volumeAttributes struct {
	// Repository is the name of the LFSRepository to mount.
	Repository string
	// Revision is the 40-hex commit id to mount.
	Revision string
	// PodNamespace, PodName and PodUID identify the requesting pod (from podInfoOnMount).
	PodNamespace string
	PodName      string
	PodUID       string
}

// parseVolumeAttributes validates a NodePublishVolume request's volume context. Anything outside
// the contract is an error: unknown keys, a missing key, a malformed value, a volume that is not
// inline ephemeral, or one that is not read-only.
func parseVolumeAttributes(volumeContext map[string]string, readonly bool) (volumeAttributes, error) {
	var a volumeAttributes

	if !readonly {
		return a, fmt.Errorf("volume must be read-only (readOnly: true)")
	}
	if got := volumeContext[ctxEphemeral]; got != "true" {
		return a, fmt.Errorf("%s must be %q, got %q: only inline ephemeral volumes are supported", ctxEphemeral, "true", got)
	}

	var unknown []string
	for k := range volumeContext {
		if k == attrRepository || k == attrRevision {
			continue
		}
		if _, ok := kubeletKeys[k]; ok {
			continue
		}
		unknown = append(unknown, k)
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return a, fmt.Errorf("unknown volume attributes: %s", strings.Join(unknown, ", "))
	}

	a.Repository = volumeContext[attrRepository]
	if a.Repository == "" {
		return a, fmt.Errorf("volume attribute %q is required", attrRepository)
	}
	if len(validation.IsDNS1123Subdomain(a.Repository)) > 0 {
		return a, fmt.Errorf("volume attribute %q: %q is not a valid LFSRepository name", attrRepository, a.Repository)
	}

	a.Revision = volumeContext[attrRevision]
	if a.Revision == "" {
		return a, fmt.Errorf("volume attribute %q is required", attrRevision)
	}
	if !revisionPattern.MatchString(a.Revision) {
		return a, fmt.Errorf("volume attribute %q: %q is not a full 40-character lower-case hex commit id (branch and tag names are not accepted)", attrRevision, a.Revision)
	}

	a.PodNamespace = volumeContext[ctxPodNS]
	if a.PodNamespace == "" {
		return a, fmt.Errorf("%s is required: the CSIDriver object must set podInfoOnMount", ctxPodNS)
	}
	if len(validation.IsDNS1123Label(a.PodNamespace)) > 0 {
		return a, fmt.Errorf("%s: %q is not a valid namespace name", ctxPodNS, a.PodNamespace)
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
