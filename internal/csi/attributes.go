// Package csi holds the CSI node and identity services and the contract for what a publish call
// says about its volume.
package csi

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/ziad-hsn/gitlfs-csi/internal/settings"
)

// What the kubelet adds about the pod when the CSIDriver object sets podInfoOnMount.
const (
	ctxPodName = "csi.storage.k8s.io/pod.name"
	ctxPodNS   = "csi.storage.k8s.io/pod.namespace"
	ctxPodUID  = "csi.storage.k8s.io/pod.uid"
	ctxSAName  = "csi.storage.k8s.io/serviceAccount.name"
)

var (
	// systemPrefixes start the keys that the kubelet and the provisioner add to a volume's
	// context. New versions of both add keys, so those the driver does not read are passed over.
	systemPrefixes = []string{"csi.storage.k8s.io/", "storage.kubernetes.io/"}
	uidPattern     = regexp.MustCompile(`^[0-9a-fA-F-]{1,64}$`)
)

// volumeAttributes is the checked volume context of one publish call.
type volumeAttributes struct {
	// Settings are what the author of the volume set as volume attributes.
	settings.Settings
	// PodNamespace, PodName and PodUID say which pod the volume is for, and ServiceAccount is the
	// ServiceAccount the pod runs as.
	PodNamespace   string
	PodName        string
	PodUID         string
	ServiceAccount string
}

// parseVolumeAttributes checks the volume context of a NodePublishVolume request. Anything
// outside the contract is an error: a key the author may not set, a missing key, a value that
// is not what its key takes.
func parseVolumeAttributes(volumeContext map[string]string) (volumeAttributes, error) {
	var a volumeAttributes

	var unknown []string
	for key := range volumeContext {
		if slices.Contains(settings.Names, key) || slices.ContainsFunc(systemPrefixes, func(p string) bool { return strings.HasPrefix(key, p) }) {
			continue
		}
		unknown = append(unknown, key)
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return a, fmt.Errorf("unknown volume attributes: %s (the driver takes %s)", strings.Join(unknown, ", "), strings.Join(settings.Names, ", "))
	}
	var err error
	if a.Settings, err = settings.Parse(volumeContext); err != nil {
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
