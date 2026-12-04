// Package repository defines the LFSRepository custom resource: an admin-defined allow-list entry
// that names a Git repository and its Git LFS server, plus the credentials to reach them.
// Pods reference a repository by name only.
//
// The CRD in charts/gitlfs-csi/crds and the DeepCopy methods are generated from this file by
// controller-gen (make manifests generate).
//
// +kubebuilder:object:generate=true
// +groupName=gitlfs-csi.ziad-hsn.github.io
// +versionName=v1alpha1
package repository

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// LFSRepository names a Git repository and its Git LFS server that pods may mount at a pinned
// commit through the CSI driver. Pods reference it by name only; URLs and credentials never
// appear in pod specs.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Git",type=string,JSONPath=`.spec.git.url`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type LFSRepository struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec Spec `json:"spec"`
	// +optional
	Status Status `json:"status,omitempty"`
}

// LFSRepositoryList is a list of LFSRepository objects.
//
// +kubebuilder:object:root=true
type LFSRepositoryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []LFSRepository `json:"items"`
}

// Spec is the desired configuration of an LFSRepository.
type Spec struct {
	// git is the Git remote, spoken to over smart HTTP protocol v2.
	Git Git `json:"git"`
	// lfs is the Git LFS server. When it or its url is omitted, the endpoint is taken from
	// .lfsconfig in the fetched tree, else derived from the Git URL.
	// +optional
	LFS *LFS `json:"lfs,omitempty"`
	// allowedNamespaces lists the namespaces whose pods may mount this repository.
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	AllowedNamespaces []string `json:"allowedNamespaces"`
}

// Git describes the Git remote.
type Git struct {
	// url is the http or https URL of the repository, without userinfo, query or fragment.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule=`self.matches('^https?://')`,message="url scheme must be http or https"
	// +kubebuilder:validation:XValidation:rule=`self.matches('^https?://[^/?#@\\s]+([/?#].*)?$')`,message="url must have a host and must not contain userinfo"
	// +kubebuilder:validation:XValidation:rule=`!self.contains('?') && !self.contains('#')`,message="url must not contain a query or fragment"
	URL string `json:"url"`
	// credentialsSecretRef names a Secret of type kubernetes.io/basic-auth (keys username and
	// password) in the driver's namespace. Omitted means anonymous access.
	// +optional
	CredentialsSecretRef *SecretRef `json:"credentialsSecretRef,omitempty"`
}

// LFS describes the Git LFS server.
type LFS struct {
	// url is the http or https URL of the LFS endpoint, without userinfo, query or fragment.
	// +optional
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule=`self.matches('^https?://')`,message="url scheme must be http or https"
	// +kubebuilder:validation:XValidation:rule=`self.matches('^https?://[^/?#@\\s]+([/?#].*)?$')`,message="url must have a host and must not contain userinfo"
	// +kubebuilder:validation:XValidation:rule=`!self.contains('?') && !self.contains('#')`,message="url must not contain a query or fragment"
	URL string `json:"url,omitempty"`
	// credentialsSecretRef names a Secret of type kubernetes.io/basic-auth (keys username and
	// password) in the driver's namespace. Omitted means anonymous access.
	// +optional
	CredentialsSecretRef *SecretRef `json:"credentialsSecretRef,omitempty"`
}

// SecretRef names a Secret in the driver's own namespace.
type SecretRef struct {
	// name is the name of the Secret.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name"`
}

// Status is the observed state of an LFSRepository.
type Status struct {
	// observedGeneration is the generation the status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// conditions describe the state of the repository.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// groupVersion is the API group and version of the LFSRepository resource.
var groupVersion = schema.GroupVersion{Group: "gitlfs-csi.ziad-hsn.github.io", Version: "v1alpha1"}

// AddToScheme registers the LFSRepository types with a scheme, so that a client can decode
// them.
func AddToScheme(s *runtime.Scheme) error {
	s.AddKnownTypes(groupVersion, &LFSRepository{}, &LFSRepositoryList{})
	metav1.AddToGroupVersion(s, groupVersion)
	return nil
}
