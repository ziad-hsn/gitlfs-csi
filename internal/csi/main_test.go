package csi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typedeventsv1 "k8s.io/client-go/kubernetes/typed/events/v1"
	"k8s.io/client-go/tools/events"

	"github.com/ziad-hsn/gitlfs-csi/internal/mount"
	"github.com/ziad-hsn/gitlfs-csi/internal/mount/mounttest"
	"github.com/ziad-hsn/gitlfs-csi/internal/repository"
	"github.com/ziad-hsn/gitlfs-csi/internal/repository/repositorytest"
	"github.com/ziad-hsn/gitlfs-csi/internal/store"
	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// The Node tests mount trees, so the tests run in a mount namespace of their own where the
// kernel allows one. They stop the API server that the Node tests start on first use.
func TestMain(m *testing.M) {
	mounttest.Enter()
	code := m.Run()
	if stopEvents != nil {
		stopEvents()
	}
	if err := errors.Join(repositorytest.Stop(), removeFetchedStore()); err != nil {
		fmt.Fprintln(os.Stderr, "cleaning up after the tests:", err)
		code = 1
	}
	os.Exit(code)
}

var (
	fetchedOnce sync.Once
	fetched     *store.Store
	fetchedRoot string
	errFetched  error
)

// fetchedStore returns a store that holds the tree of smallCommit already, and its directory. A
// publish from it does not wait for a download, so the tests that need no fetch share it. Each
// uses volume ids of its own. A volume the tests never unpublish keeps the tree in the store.
func fetchedStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	gitURL, commit := mustEnv(t, "LFSCSI_TEST_GIT_URL"), smallCommit(t)
	source := store.Repository{
		GitURL:         gitURL,
		GitCredentials: transport.Credentials{Username: mustEnv(t, "LFSCSI_TEST_GIT_USERNAME"), Password: mustEnv(t, "LFSCSI_TEST_GIT_PASSWORD")},
		LFSCredentials: transport.Credentials{Username: mustEnv(t, "LFSCSI_TEST_LFS_USERNAME"), Password: mustEnv(t, "LFSCSI_TEST_LFS_PASSWORD")},
	}
	fetchedOnce.Do(func() {
		if fetchedRoot, errFetched = os.MkdirTemp("", "store"); errFetched != nil {
			return
		}
		if fetched, errFetched = store.Open(fetchedRoot); errFetched != nil {
			return
		}
		tree, err := store.TreeOf(gitURL, commit)
		if err != nil {
			errFetched = err
			return
		}
		if errFetched = fetched.AddReference("kept-by-the-tests", tree); errFetched != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		_, errFetched = fetched.Ensure(ctx, source, commit)
	})
	if errFetched != nil {
		t.Fatal(errFetched)
	}
	return fetched, fetchedRoot
}

func removeFetchedStore() error {
	if fetched != nil {
		fetched.Close()
	}
	if fetchedRoot == "" {
		return nil
	}
	return os.RemoveAll(fetchedRoot)
}

// The Node tests talk to a real Git server and a real LFS server. A missing variable is a
// failure, not a skip.
func mustEnv(t testing.TB, key string) string {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		t.Fatalf("environment variable %s is required (tests use real servers)", key)
	}
	return v
}

// smallCommit is a commit of the test repository that is quick to fetch: one of the commits no
// branch points at.
func smallCommit(t testing.TB) string {
	commit, _, _ := strings.Cut(mustEnv(t, "LFSCSI_TEST_NON_TIP_COMMITS"), ",")
	return commit
}

// objects numbers the API objects of the tests, which share one API server.
var objects atomic.Int64

func basicAuth(name, username, password string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: repositorytest.Namespace, Name: name},
		Type:       corev1.SecretTypeBasicAuth,
		StringData: map[string]string{corev1.BasicAuthUsernameKey: username, corev1.BasicAuthPasswordKey: password},
	}
}

// testRepository creates an LFSRepository for the test repository that pods of the given
// namespaces may mount, together with its two Secrets, and returns its name. The LFS endpoint is
// left to the repository's own configuration.
func testRepository(t *testing.T, namespaces ...string) string {
	t.Helper()
	return createRepository(t, mustEnv(t, "LFSCSI_TEST_GIT_URL"), mustEnv(t, "LFSCSI_TEST_GIT_USERNAME"), mustEnv(t, "LFSCSI_TEST_GIT_PASSWORD"), namespaces...)
}

// createRepository creates an LFSRepository with the given Git URL and Git credentials, and the
// LFS credentials of the test repository.
func createRepository(t *testing.T, gitURL, gitUsername, gitPassword string, namespaces ...string) string {
	t.Helper()
	n := objects.Add(1)
	name, git, lfs := fmt.Sprintf("models-%d", n), fmt.Sprintf("git-%d", n), fmt.Sprintf("lfs-%d", n)
	repositorytest.Create(t, basicAuth(git, gitUsername, gitPassword))
	repositorytest.Create(t, basicAuth(lfs, mustEnv(t, "LFSCSI_TEST_LFS_USERNAME"), mustEnv(t, "LFSCSI_TEST_LFS_PASSWORD")))
	repositorytest.Create(t, &repository.LFSRepository{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: repository.Spec{
			Git:               repository.Git{URL: gitURL, CredentialsSecretRef: &repository.SecretRef{Name: git}},
			LFS:               &repository.LFS{CredentialsSecretRef: &repository.SecretRef{Name: lfs}},
			AllowedNamespaces: namespaces,
		},
	})
	return name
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
// driver's recorder writes them to the cluster's. The namespaces the tests put pods in exist.
func testEvents(t *testing.T) events.EventRecorder {
	t.Helper()
	config := repositorytest.Config(t)
	eventsOnce.Do(func() {
		clientset, err := kubernetes.NewForConfig(config)
		if err != nil {
			errEvents = err
			return
		}
		eventsClient = clientset.EventsV1()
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
	for _, namespace := range []string{"ml", "batch", "other"} {
		repositorytest.EnsureNamespace(t, namespace)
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

// forPod makes a publish request come from the pod with the given name instead of the one
// publishRequest names, so that a test finds its own events.
func forPod(req *csipb.NodePublishVolumeRequest, name string) *csipb.NodePublishVolumeRequest {
	req.VolumeContext[ctxPodName] = name
	req.VolumeContext[ctxPodUID] = fmt.Sprintf("%08x-0000-4000-8000-000000000000", objects.Add(1))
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
func startNode(t *testing.T, s *store.Store, wait time.Duration) (csipb.NodeClient, *Node) {
	t.Helper()
	return startNodeLogging(t, s, wait, testLog{t})
}

// startNodeLogging is startNode with the service's log written to w.
func startNodeLogging(t *testing.T, s *store.Store, wait time.Duration, w io.Writer) (csipb.NodeClient, *Node) {
	t.Helper()
	node, err := NewNode(NodeOptions{
		NodeID:       "node-1",
		Store:        s,
		Repositories: repository.NewReader(repositorytest.Client(t), repositorytest.Namespace),
		PublishWait:  wait,
		Log:          slog.New(slog.NewTextHandler(w, nil)),
		Events:       testEvents(t),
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

// publishRequest is the request the kubelet sends for an inline ephemeral volume of a pod in
// namespace.
func publishRequest(volumeID, target, repo, revision, namespace string) *csipb.NodePublishVolumeRequest {
	return &csipb.NodePublishVolumeRequest{
		VolumeId:   volumeID,
		TargetPath: target,
		Readonly:   true,
		VolumeCapability: &csipb.VolumeCapability{
			AccessType: &csipb.VolumeCapability_Mount{Mount: &csipb.VolumeCapability_MountVolume{}},
			AccessMode: &csipb.VolumeCapability_AccessMode{Mode: csipb.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		},
		VolumeContext: map[string]string{
			AttrRepository: repo,
			AttrRevision:   revision,
			ctxEphemeral:   "true",
			ctxPodNS:       namespace,
			ctxPodName:     "pod",
			ctxPodUID:      "4c2c2d5c-6f0b-4a43-9d0e-1e2f3a4b5c6d",
			ctxSAName:      "default",
		},
	}
}

// referenced reports whether a volume has a reference in the store in root. The store names the
// reference by the SHA-256 of the volume id.
func referenced(t *testing.T, root, volumeID string) bool {
	t.Helper()
	sum := sha256.Sum256([]byte(volumeID))
	_, err := os.Lstat(filepath.Join(root, "refs", hex.EncodeToString(sum[:])))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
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
