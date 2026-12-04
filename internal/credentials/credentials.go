// Package credentials finds what a pod may use to sign in to Git and LFS servers: the Secrets
// its ServiceAccount links to.
//
// A Secret takes part when the ServiceAccount lists it under secrets, its type is
// kubernetes.io/basic-auth, and it has annotations whose keys start with AnnotationPrefix. The
// value of each such annotation is the URL the Secret's user name and password are for: a
// server, or a path on one. Tekton links Git credentials to a ServiceAccount the same way, with
// a prefix of its own.
package credentials

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/ziad-hsn/gitlfs-csi/internal/askpass"
)

// AnnotationPrefix starts the keys of the annotations that say which URLs a Secret is for, as
// in gitlfs-csi.ziad-hsn.github.io/git-0.
const AnnotationPrefix = "gitlfs-csi.ziad-hsn.github.io/git-"

var (
	// ErrMisconfigured is wrapped by the error for a ServiceAccount that does not exist and for
	// a Secret that is linked and annotated but cannot be used as it is.
	ErrMisconfigured = errors.New("the Git credentials of the ServiceAccount cannot be used")
	// ErrUnavailable is wrapped by the error for a read the API server did not answer or
	// refused. Its text can contain the API server's address.
	ErrUnavailable = errors.New("the API server could not be read")
)

// Found is what the Secrets of a ServiceAccount hold.
type Found struct {
	// Credentials has one entry for each URL that an annotation of a linked Secret names.
	Credentials []askpass.Credential
	// Missing names the Secrets the ServiceAccount lists that do not exist.
	Missing []string
}

// Reader reads ServiceAccounts and the Secrets they link to from the API server.
type Reader struct {
	client kubernetes.Interface
	log    *slog.Logger
}

// NewReader returns a Reader. It needs the right to get ServiceAccounts and Secrets in the
// namespaces of the pods it is asked about.
func NewReader(client kubernetes.Interface, log *slog.Logger) *Reader {
	return &Reader{client: client, log: log}
}

// ForServiceAccount returns the credentials in the Secrets that the ServiceAccount links to.
// Everything is read on every call, so a changed Secret is used by the next clone. Errors name
// objects and keys, never values.
func (r *Reader) ForServiceAccount(ctx context.Context, namespace, name string) (*Found, error) {
	account, err := r.client.CoreV1().ServiceAccounts(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w: ServiceAccount %s/%s does not exist", ErrMisconfigured, namespace, name)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: ServiceAccount %s/%s: %w", ErrUnavailable, namespace, name, err)
	}
	found := &Found{}
	seen := map[string]bool{}
	// origin says, for each URL, which Secret and annotation named it.
	origin := map[string]string{}
	for _, ref := range account.Secrets {
		if ref.Name == "" || seen[ref.Name] {
			continue
		}
		seen[ref.Name] = true
		secret, err := r.client.CoreV1().Secrets(namespace).Get(ctx, ref.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			found.Missing = append(found.Missing, ref.Name)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%w: Secret %s/%s: %w", ErrUnavailable, namespace, ref.Name, err)
		}
		keys := slices.DeleteFunc(slices.Sorted(maps.Keys(secret.Annotations)), func(key string) bool {
			return !strings.HasPrefix(key, AnnotationPrefix)
		})
		if len(keys) == 0 {
			continue
		}
		if secret.Type != corev1.SecretTypeBasicAuth {
			r.log.Warn("a linked Secret with Git annotations is not used: its type is not kubernetes.io/basic-auth",
				"namespace", namespace, "secret", ref.Name, "type", string(secret.Type))
			continue
		}
		username, hasUsername := secret.Data[corev1.BasicAuthUsernameKey]
		password, hasPassword := secret.Data[corev1.BasicAuthPasswordKey]
		if !hasUsername || !hasPassword {
			return nil, fmt.Errorf("%w: Secret %s/%s needs both keys %q and %q", ErrMisconfigured,
				namespace, ref.Name, corev1.BasicAuthUsernameKey, corev1.BasicAuthPasswordKey)
		}
		for _, key := range keys {
			url, err := askpass.Normalize(secret.Annotations[key])
			if err != nil {
				return nil, fmt.Errorf("%w: Secret %s/%s, annotation %s: %w", ErrMisconfigured, namespace, ref.Name, key, err)
			}
			here := fmt.Sprintf("Secret %s annotation %s", ref.Name, key)
			if other, twice := origin[url]; twice {
				return nil, fmt.Errorf("%w: in namespace %s two credentials are for %s: %s, and %s", ErrMisconfigured, namespace, url, other, here)
			}
			origin[url] = here
			found.Credentials = append(found.Credentials, askpass.Credential{URL: url, Username: string(username), Password: string(password)})
		}
	}
	return found, nil
}
