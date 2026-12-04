package repository

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

var (
	// ErrNotFound is wrapped by the error for an LFSRepository that does not exist.
	ErrNotFound = errors.New("LFSRepository not found")
	// ErrMisconfigured is wrapped by the error for an LFSRepository that exists but cannot be
	// used: its spec is invalid, or a Secret it names is missing or not usable.
	ErrMisconfigured = errors.New("LFSRepository is misconfigured")
	// ErrUnavailable is wrapped by the error for a read the API server did not answer or
	// refused. Its text can contain the API server's address.
	ErrUnavailable = errors.New("the API server could not be read")
)

// Resolved is an LFSRepository together with the credentials its Secrets hold.
//
// +kubebuilder:object:generate=false
type Resolved struct {
	Spec Spec
	// GitCredentials and LFSCredentials are zero when the spec names no Secret for them.
	GitCredentials transport.Credentials
	LFSCredentials transport.Credentials
}

// Reader reads LFSRepository objects and the Secrets they name from the API server.
//
// +kubebuilder:object:generate=false
type Reader struct {
	client client.Reader
	// namespace is the driver's own namespace, the only place credentials are read from.
	namespace string
}

// NewReader returns a Reader that takes credentials from Secrets in namespace.
func NewReader(c client.Reader, namespace string) *Reader {
	return &Reader{client: c, namespace: namespace}
}

// Get returns the LFSRepository with the given name and its credentials. Secrets are read on
// every call, so a rotated credential is used by the next fetch. Errors name objects and keys,
// never values.
func (r *Reader) Get(ctx context.Context, name string) (*Resolved, error) {
	var repo LFSRepository
	if err := r.client.Get(ctx, client.ObjectKey{Name: name}, &repo); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: %q", ErrNotFound, name)
		}
		return nil, fmt.Errorf("%w: LFSRepository %q: %w", ErrUnavailable, name, err)
	}
	if err := repo.Spec.validate(); err != nil {
		return nil, fmt.Errorf("%w: %q: %w", ErrMisconfigured, name, err)
	}
	resolved := &Resolved{Spec: repo.Spec}
	var err error
	if resolved.GitCredentials, err = r.credentials(ctx, name, "spec.git.credentialsSecretRef", repo.Spec.Git.CredentialsSecretRef); err != nil {
		return nil, err
	}
	if repo.Spec.LFS != nil {
		if resolved.LFSCredentials, err = r.credentials(ctx, name, "spec.lfs.credentialsSecretRef", repo.Spec.LFS.CredentialsSecretRef); err != nil {
			return nil, err
		}
	}
	return resolved, nil
}

// credentials reads the Secret of type kubernetes.io/basic-auth that the field of the
// LFSRepository called name refers to. A nil reference means anonymous access.
func (r *Reader) credentials(ctx context.Context, name, field string, ref *SecretRef) (transport.Credentials, error) {
	if ref == nil {
		return transport.Credentials{}, nil
	}
	misconfigured := func(format string, args ...any) (transport.Credentials, error) {
		return transport.Credentials{}, fmt.Errorf("%w: %q: %s: the Secret %s/%s %s", ErrMisconfigured, name, field, r.namespace, ref.Name, fmt.Sprintf(format, args...))
	}
	var secret corev1.Secret
	if err := r.client.Get(ctx, client.ObjectKey{Namespace: r.namespace, Name: ref.Name}, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			return misconfigured("does not exist")
		}
		return transport.Credentials{}, fmt.Errorf("%w: Secret %s/%s: %w", ErrUnavailable, r.namespace, ref.Name, err)
	}
	if secret.Type != corev1.SecretTypeBasicAuth {
		return misconfigured("has type %q, want %q", secret.Type, corev1.SecretTypeBasicAuth)
	}
	username, password := secret.Data[corev1.BasicAuthUsernameKey], secret.Data[corev1.BasicAuthPasswordKey]
	if len(username) == 0 || len(password) == 0 {
		return misconfigured("needs the keys %q and %q, both with a value", corev1.BasicAuthUsernameKey, corev1.BasicAuthPasswordKey)
	}
	return transport.Credentials{Username: string(username), Password: string(password)}, nil
}
