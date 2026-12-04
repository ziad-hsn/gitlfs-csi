// Package repositorytest runs an API server that has the LFSRepository resource, for tests.
package repositorytest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/ziad-hsn/gitlfs-csi/internal/repository"
	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// Namespace is the namespace the server has for the driver's Secrets.
const Namespace = "driver"

var (
	once      sync.Once
	server    *envtest.Environment
	apiConfig *rest.Config
	apiClient client.Client
	errStart  error
)

// Client returns a client for an API server that has the LFSRepository resource and the
// namespace Namespace. The first call starts the server from the binaries that the environment
// variable KUBEBUILDER_ASSETS points to; without the variable the test fails. The tests of a
// package share the server, so each uses object names of its own. Stop ends the server.
func Client(t testing.TB) client.Client {
	t.Helper()
	once.Do(func() { errStart = start() })
	if errStart != nil {
		t.Fatal(errStart)
	}
	return apiClient
}

// Config returns how to reach the API server that Client uses, for a test that needs a client
// of another kind.
func Config(t testing.TB) *rest.Config {
	t.Helper()
	Client(t)
	return rest.CopyConfig(apiConfig)
}

// KubeConfig returns a kubeconfig file's content for the API server that Client uses, for a
// test that starts another process.
func KubeConfig(t testing.TB) []byte {
	t.Helper()
	Client(t)
	return server.KubeConfig
}

// numbered counts the repositories CreateRepository has made, for names of their own.
var numbered atomic.Int64

// CreateRepository creates an LFSRepository for the Git repository at gitURL that pods of the
// given namespaces may mount, with one Secret for each pair of credentials, and returns its
// name. The LFS endpoint is left to the repository's own configuration. The objects are deleted
// when the test ends.
func CreateRepository(t testing.TB, gitURL string, git, lfs transport.Credentials, namespaces ...string) string {
	t.Helper()
	n := numbered.Add(1)
	name, gitSecret, lfsSecret := fmt.Sprintf("models-%d", n), fmt.Sprintf("git-%d", n), fmt.Sprintf("lfs-%d", n)
	for secret, creds := range map[string]transport.Credentials{gitSecret: git, lfsSecret: lfs} {
		Create(t, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: secret},
			Type:       corev1.SecretTypeBasicAuth,
			StringData: map[string]string{corev1.BasicAuthUsernameKey: creds.Username, corev1.BasicAuthPasswordKey: creds.Password},
		})
	}
	Create(t, &repository.LFSRepository{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: repository.Spec{
			Git:               repository.Git{URL: gitURL, CredentialsSecretRef: &repository.SecretRef{Name: gitSecret}},
			LFS:               &repository.LFS{CredentialsSecretRef: &repository.SecretRef{Name: lfsSecret}},
			AllowedNamespaces: namespaces,
		},
	})
	return name
}

// EnsureNamespace creates a namespace unless it exists. It stays for the rest of the test run:
// without a controller manager the API server cannot finish deleting one.
func EnsureNamespace(t testing.TB, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err := Client(t).Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
}

func start() error {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		return errors.New("environment variable KUBEBUILDER_ASSETS is required (tests use a real API server; see the README)")
	}
	crds, err := crdDir()
	if err != nil {
		return err
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{crds}, ErrorIfCRDPathMissing: true}
	config, err := env.Start()
	if err != nil {
		return err
	}
	server, apiConfig = env, config
	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), repository.AddToScheme(scheme)); err != nil {
		return err
	}
	if apiClient, err = client.New(config, client.Options{Scheme: scheme}); err != nil {
		return err
	}
	return apiClient.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: Namespace}})
}

// Stop ends the API server if a test started it. Call it in TestMain after the tests.
func Stop() error {
	if server == nil {
		return nil
	}
	return server.Stop()
}

// Create stores an object and deletes it when the test ends.
func Create(t testing.TB, obj client.Object) {
	t.Helper()
	c := Client(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := c.Create(ctx, obj); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := c.Delete(ctx, obj); err != nil {
			t.Error(err)
		}
	})
}

// crdDir returns the chart's CRD directory in the module whose tests are running.
func crdDir() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return filepath.Join(dir, "charts", "gitlfs-csi", "crds"), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("no go.mod in the working directory or above it")
		}
		dir = parent
	}
}
