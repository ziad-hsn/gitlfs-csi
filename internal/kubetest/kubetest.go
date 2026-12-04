// Package kubetest runs an API server for tests: a kube-apiserver with its etcd, started from
// the binaries that the environment variable KUBEBUILDER_ASSETS points to.
package kubetest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

var (
	once      sync.Once
	server    *envtest.Environment
	apiConfig *rest.Config
	clientset kubernetes.Interface
	errStart  error
	// numbered counts the namespaces Namespace has made, for names of their own.
	numbered atomic.Int64
)

// Client returns a client for the API server. The first call starts the server; without
// KUBEBUILDER_ASSETS the test fails. The tests of a package share the server. Stop ends it.
func Client(t testing.TB) kubernetes.Interface {
	t.Helper()
	once.Do(func() { errStart = start() })
	if errStart != nil {
		t.Fatal(errStart)
	}
	return clientset
}

func start() error {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		return errors.New("environment variable KUBEBUILDER_ASSETS is required (tests use a real API server; see CONTRIBUTING.md)")
	}
	env := &envtest.Environment{}
	config, err := env.Start()
	if err != nil {
		return err
	}
	server, apiConfig = env, config
	clientset, err = kubernetes.NewForConfig(config)
	return err
}

// Config returns how to reach the API server, for a test that makes a client of its own.
func Config(t testing.TB) *rest.Config {
	t.Helper()
	Client(t)
	return rest.CopyConfig(apiConfig)
}

// KubeConfig returns the content of a kubeconfig file for the API server, for a test that
// starts another process.
func KubeConfig(t testing.TB) []byte {
	t.Helper()
	Client(t)
	return server.KubeConfig
}

// Stop ends the API server if a test started it. Call it in TestMain after the tests.
func Stop() error {
	if server == nil {
		return nil
	}
	return server.Stop()
}

// Namespace creates a namespace and returns its name. It stays for the rest of the test run:
// without a controller manager the API server cannot finish deleting one.
func Namespace(t testing.TB) string {
	t.Helper()
	name := fmt.Sprintf("test-%d", numbered.Add(1))
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, err := Client(t).CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return name
}
