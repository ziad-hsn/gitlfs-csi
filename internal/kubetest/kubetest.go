// Package kubetest runs an API server for tests: a kube-apiserver with its etcd, started from
// the binaries that the environment variable KUBEBUILDER_ASSETS points to.
package kubetest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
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

// Stop ends the API server if a test started it, and the recorder of events before it. Call it
// in TestMain after the tests.
func Stop() error {
	if stopRecorder != nil {
		stopRecorder()
	}
	if server == nil {
		return nil
	}
	return server.Stop()
}

var (
	recorderOnce sync.Once
	recorder     events.EventRecorder
	stopRecorder func()
	errRecorder  error
)

// Recorder returns a recorder that writes events to the API server, as the driver's recorder
// writes them to a cluster's. The tests of a package share it.
func Recorder(t testing.TB) events.EventRecorder {
	t.Helper()
	client := Client(t)
	recorderOnce.Do(func() {
		broadcaster := events.NewBroadcaster(&events.EventSinkImpl{Interface: client.EventsV1()})
		ctx, cancel := context.WithCancel(context.Background())
		if err := broadcaster.StartRecordingToSinkWithContext(ctx); err != nil {
			cancel()
			errRecorder = err
			return
		}
		stopRecorder = func() {
			cancel()
			broadcaster.Shutdown()
		}
		recorder = broadcaster.NewRecorder(scheme.Scheme, "gitlfs-csi")
	})
	if errRecorder != nil {
		t.Fatal(errRecorder)
	}
	return recorder
}

// Events returns the events about one object, oldest first.
func Events(t testing.TB, namespace, kind, name string) []eventsv1.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	list, err := Client(t).EventsV1().Events(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var found []eventsv1.Event
	for _, e := range list.Items {
		if e.Regarding.Kind == kind && e.Regarding.Name == name {
			found = append(found, e)
		}
	}
	slices.SortFunc(found, func(a, b eventsv1.Event) int { return a.EventTime.Compare(b.EventTime.Time) })
	return found
}

// WaitForEvents waits until an object has events with exactly the given reasons, in that order,
// and returns them. Events reach the API server some time after they are recorded.
func WaitForEvents(t testing.TB, namespace, kind, name string, reasons ...string) []eventsv1.Event {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		found := Events(t, namespace, kind, name)
		var got []string
		for _, e := range found {
			got = append(got, e.Reason)
		}
		if slices.Equal(got, reasons) {
			return found
		}
		if time.Now().After(deadline) {
			t.Fatalf("events on %s %s/%s: %v, want %v", kind, namespace, name, got, reasons)
		}
		time.Sleep(200 * time.Millisecond)
	}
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
