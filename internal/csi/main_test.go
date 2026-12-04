package csi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	typedeventsv1 "k8s.io/client-go/kubernetes/typed/events/v1"
	"k8s.io/client-go/tools/events"

	"github.com/ziad-hsn/gitlfs-csi/internal/credentials"
	"github.com/ziad-hsn/gitlfs-csi/internal/git/gittest"
	"github.com/ziad-hsn/gitlfs-csi/internal/kubetest"
	"github.com/ziad-hsn/gitlfs-csi/internal/mount"
	"github.com/ziad-hsn/gitlfs-csi/internal/mount/mounttest"
	"github.com/ziad-hsn/gitlfs-csi/internal/volumes"
)

// The Node tests mount directories, so they run in a mount namespace of their own where the
// kernel allows one. They run git, and they stop the API server that they start on first use.
func TestMain(m *testing.M) {
	gittest.Askpass()
	mounttest.Enter()
	code := m.Run()
	if stopEvents != nil {
		stopEvents()
	}
	if err := kubetest.Stop(); err != nil {
		fmt.Fprintln(os.Stderr, "stopping the API server:", err)
		code = 1
	}
	os.Exit(code)
}

// counter counts the clones a store has ended.
type counter struct {
	done, failed atomic.Int32
}

func (c *counter) CloneDone(_ time.Duration, err error) {
	c.done.Add(1)
	if err != nil {
		c.failed.Add(1)
	}
}

// testStore is a store of volumes in a directory of its own.
type testStore struct {
	*volumes.Store
	root   string
	clones *counter
}

func openStore(t *testing.T) *testStore {
	t.Helper()
	s := &testStore{root: filepath.Join(t.TempDir(), "store"), clones: &counter{}}
	var err error
	if s.Store, err = volumes.Open(s.root, gittest.Runner(t, 0), volumes.WithRecorder(s.clones)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// referenced reports whether the store has a reference for a volume at a target path.
func (s *testStore) referenced(t *testing.T, volumeID, target string) bool {
	t.Helper()
	_, err := os.Lstat(filepath.Join(s.root, "refs", digest(volumeID), digest(target)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// empty fails the test unless the store holds nothing: no volume, no reference, no clone.
func (s *testStore) empty(t *testing.T) {
	t.Helper()
	for _, dir := range []string{"volumes", "refs", "tmp"} {
		if left := listing(t, filepath.Join(s.root, dir)); len(left) != 0 {
			t.Fatalf("%s is not empty: %v", dir, left)
		}
	}
}

// The ServiceAccounts every namespace of the tests has.
const (
	// accountReader links to a Secret with the credential of the test server.
	accountReader = "reader"
	// accountPlain links to nothing.
	accountPlain = "plain"
)

// testNamespace creates a namespace with the ServiceAccounts of the tests.
func testNamespace(t *testing.T) string {
	t.Helper()
	ns := kubetest.Namespace(t)
	server := gittest.Credentials(t)[0]
	createSecret(t, ns, "git-server", server.Username, server.Password, server.URL)
	createAccount(t, ns, accountReader, "git-server")
	createAccount(t, ns, accountPlain)
	return ns
}

// createSecret creates a Secret of type kubernetes.io/basic-auth that is for the given URLs.
func createSecret(t *testing.T, namespace, name, username, password string, urls ...string) {
	t.Helper()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{}},
		Type:       corev1.SecretTypeBasicAuth,
		StringData: map[string]string{corev1.BasicAuthUsernameKey: username, corev1.BasicAuthPasswordKey: password},
	}
	for i, u := range urls {
		secret.Annotations[fmt.Sprintf("%s%d", credentials.AnnotationPrefix, i)] = u
	}
	if _, err := kubetest.Client(t).CoreV1().Secrets(namespace).Create(testCtx(t), secret, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// createAccount creates a ServiceAccount that links to the named Secrets.
func createAccount(t *testing.T, namespace, name string, secrets ...string) {
	t.Helper()
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name}}
	for _, s := range secrets {
		account.Secrets = append(account.Secrets, corev1.ObjectReference{Name: s})
	}
	if _, err := kubetest.Client(t).CoreV1().ServiceAccounts(namespace).Create(testCtx(t), account, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// lockedBuffer collects the log of a service for a test to read.
type lockedBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var (
	eventsOnce   sync.Once
	recorder     events.EventRecorder
	eventsClient typedeventsv1.EventsV1Interface
	stopEvents   func()
	errEvents    error
)

// testEvents returns a recorder that writes events to the API server of the tests, as the
// driver's recorder writes them to the cluster's.
func testEvents(t *testing.T) events.EventRecorder {
	t.Helper()
	client := kubetest.Client(t)
	eventsOnce.Do(func() {
		eventsClient = client.EventsV1()
		broadcaster := events.NewBroadcaster(&events.EventSinkImpl{Interface: eventsClient})
		ctx, cancel := context.WithCancel(context.Background())
		if err := broadcaster.StartRecordingToSinkWithContext(ctx); err != nil {
			cancel()
			errEvents = err
			return
		}
		stopEvents = func() {
			cancel()
			broadcaster.Shutdown()
		}
		recorder = broadcaster.NewRecorder(scheme.Scheme, "gitlfs-csi")
	})
	if errEvents != nil {
		t.Fatal(errEvents)
	}
	return recorder
}

// podEvents returns the events on a pod, oldest first.
func podEvents(t *testing.T, namespace, pod string) []eventsv1.Event {
	t.Helper()
	testEvents(t)
	list, err := eventsClient.Events(namespace).List(testCtx(t), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var found []eventsv1.Event
	for _, e := range list.Items {
		if e.Regarding.Kind == "Pod" && e.Regarding.Name == pod {
			found = append(found, e)
		}
	}
	slices.SortFunc(found, func(a, b eventsv1.Event) int { return a.EventTime.Compare(b.EventTime.Time) })
	return found
}

// waitForEvents waits until a pod has events with exactly the given reasons, in that order,
// and returns them. Events reach the API server some time after they are recorded.
func waitForEvents(t *testing.T, namespace, pod string, reasons ...string) []eventsv1.Event {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		found := podEvents(t, namespace, pod)
		var got []string
		for _, e := range found {
			got = append(got, e.Reason)
		}
		if slices.Equal(got, reasons) {
			return found
		}
		if time.Now().After(deadline) {
			t.Fatalf("events on pod %s/%s: %v, want %v", namespace, pod, got, reasons)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// pods numbers the pods of the tests.
var pods atomic.Int64

// forPod makes a publish request come from the pod with the given name instead of the one
// publishRequest names, so that a test finds its own events.
func forPod(req *csipb.NodePublishVolumeRequest, name string) *csipb.NodePublishVolumeRequest {
	req.VolumeContext[ctxPodName] = name
	req.VolumeContext[ctxPodUID] = fmt.Sprintf("%08x-0000-4000-8000-000000000000", pods.Add(1))
	return req
}

// noEvents is the recorder of a test in which nothing may be recorded.
type noEvents struct{ t *testing.T }

func (e noEvents) Eventf(_, _ runtime.Object, _, reason, _, note string, args ...any) {
	e.t.Errorf("unexpected event %s: %s", reason, fmt.Sprintf(note, args...))
}

// testLog writes log records to the test's own log, which shows them when the test fails.
type testLog struct{ t testing.TB }

func (w testLog) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimSuffix(string(p), "\n"))
	return len(p), nil
}

// startNode serves a Node service over the store and returns a client for it and the service.
// The service logs to the test.
func startNode(t *testing.T, s *testStore, wait time.Duration) (csipb.NodeClient, *Node) {
	t.Helper()
	return startNodeLogging(t, s, wait, testLog{t})
}

// startNodeLogging is startNode with the service's log written to w.
func startNodeLogging(t *testing.T, s *testStore, wait time.Duration, w io.Writer) (csipb.NodeClient, *Node) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(w, nil))
	node, err := NewNode(NodeOptions{
		NodeID:      "node-1",
		Volumes:     s.Store,
		Credentials: credentials.NewReader(kubetest.Client(t), log),
		PublishWait: wait,
		Log:         log,
		Events:      testEvents(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	conn := serve(t, func(server *grpc.Server) { csipb.RegisterNodeServer(server, node) })
	return csipb.NewNodeClient(conn), node
}

// targetPath returns a target path the way the kubelet prepares one: the parent directory
// exists, the target does not. What a test mounts there is unmounted when the test ends.
func targetPath(t *testing.T) string {
	t.Helper()
	mounttest.Require(t)
	target := filepath.Join(t.TempDir(), "mount")
	t.Cleanup(func() {
		if err := mount.Unmount(target); err != nil {
			t.Error(err)
		}
	})
	return target
}

// smallVolume returns the attributes of a volume that is quick to clone: a commit of the test
// repository without files in LFS.
func smallVolume(t testing.TB) map[string]string {
	t.Helper()
	repo := gittest.Repositories(t)[0]
	return map[string]string{attrRepository: repo.URL, attrCommit: repo.NonTip[0]}
}

// publishRequest is the request the kubelet sends for an inline volume with the given
// attributes, of a pod in namespace that runs as the ServiceAccount with the test credential.
func publishRequest(volumeID, target, namespace string, attributes map[string]string) *csipb.NodePublishVolumeRequest {
	req := &csipb.NodePublishVolumeRequest{
		VolumeId:   volumeID,
		TargetPath: target,
		Readonly:   true,
		VolumeCapability: &csipb.VolumeCapability{
			AccessType: &csipb.VolumeCapability_Mount{Mount: &csipb.VolumeCapability_MountVolume{}},
			AccessMode: &csipb.VolumeCapability_AccessMode{Mode: csipb.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		},
		VolumeContext: map[string]string{
			"csi.storage.k8s.io/ephemeral": "true",
			ctxPodNS:                       namespace,
			ctxPodName:                     "pod",
			ctxPodUID:                      "4c2c2d5c-6f0b-4a43-9d0e-1e2f3a4b5c6d",
			ctxSAName:                      accountReader,
		},
	}
	maps.Copy(req.VolumeContext, attributes)
	return req
}

// persistent turns a request into the one the kubelet sends for a PersistentVolume that the
// provisioner made for a claim with the access mode ReadOnlyMany: nothing but the mode says
// that it is read-only.
func persistent(req *csipb.NodePublishVolumeRequest) *csipb.NodePublishVolumeRequest {
	req.Readonly = false
	req.VolumeCapability.AccessMode.Mode = csipb.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY
	req.VolumeContext["csi.storage.k8s.io/ephemeral"] = "false"
	req.VolumeContext["storage.kubernetes.io/csiProvisionerIdentity"] = "1700000000000-1234-gitlfs-csi"
	return req
}

// publish calls NodePublishVolume the way the kubelet does: again for as long as the answer is
// ABORTED, here for ten minutes at most. It returns the last answer.
func publish(node csipb.NodeClient, req *csipb.NodePublishVolumeRequest) error {
	deadline := time.Now().Add(10 * time.Minute)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		_, err := node.NodePublishVolume(ctx, req)
		cancel()
		if status.Code(err) != codes.Aborted || time.Now().After(deadline) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// listing returns one line per file below dir: its path, type and size.
func listing(t *testing.T, dir string) []string {
	t.Helper()
	var lines []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		size := info.Size()
		if d.IsDir() {
			// A directory's size depends on the file system, not on its content.
			size = 0
		}
		lines = append(lines, fmt.Sprintf("%s %s %d", rel, info.Mode(), size))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return lines
}
