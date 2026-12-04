package main

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ziad-hsn/gitlfs-csi/internal/credentials"
	"github.com/ziad-hsn/gitlfs-csi/internal/git/gittest"
	"github.com/ziad-hsn/gitlfs-csi/internal/kubetest"
	"github.com/ziad-hsn/gitlfs-csi/internal/mount"
	"github.com/ziad-hsn/gitlfs-csi/internal/mount/mounttest"
)

// startDriver starts the driver as a process of its own and returns it. A driver that is still
// running when the test ends is killed.
func startDriver(t *testing.T, args []string) *exec.Cmd {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	driver := exec.Command(binary, args...)
	driver.Env = append(os.Environ(), asDriver+"=1")
	driver.Stderr = os.Stderr
	if err := driver.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if driver.ProcessState == nil {
			_ = driver.Process.Kill()
			_ = driver.Wait()
		}
	})
	return driver
}

// stopDriver tells the driver to stop the way the kubelet does and checks that it ends cleanly.
func stopDriver(t *testing.T, driver *exec.Cmd) {
	t.Helper()
	if err := driver.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- driver.Wait() }()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatalf("the driver ended with %v", err)
		}
	case <-time.After(stopWait + 10*time.Second):
		t.Fatal("the driver did not stop")
	}
}

// publishRequest is the request the kubelet sends for a PersistentVolume of a claim with the
// access mode ReadOnlyMany, for a pod that runs as the ServiceAccount "reader" of namespace.
func publishRequest(volumeID, target, namespace, pod, repository, commit string) *csipb.NodePublishVolumeRequest {
	return &csipb.NodePublishVolumeRequest{
		VolumeId:   volumeID,
		TargetPath: target,
		VolumeCapability: &csipb.VolumeCapability{
			AccessType: &csipb.VolumeCapability_Mount{Mount: &csipb.VolumeCapability_MountVolume{}},
			AccessMode: &csipb.VolumeCapability_AccessMode{Mode: csipb.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY},
		},
		VolumeContext: map[string]string{
			"repository":                             repository,
			"commit":                                 commit,
			"csi.storage.k8s.io/ephemeral":           "false",
			"csi.storage.k8s.io/pod.namespace":       namespace,
			"csi.storage.k8s.io/pod.name":            pod,
			"csi.storage.k8s.io/pod.uid":             "7f3c1a52-8a4e-4d1b-9b0a-0d6c5e4f3a21",
			"csi.storage.k8s.io/serviceAccount.name": "reader",
		},
	}
}

// files returns the paths of the regular files below dir.
func files(t *testing.T, dir string) []string {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			paths = append(paths, strings.TrimPrefix(path, dir))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

// metric returns the value a running driver reports for one series, as text.
func metric(t *testing.T, address, series string) string {
	t.Helper()
	resp, err := http.Get("http://" + address + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(body)) {
		if value, ok := strings.CutPrefix(line, series+" "); ok {
			return strings.TrimSpace(value)
		}
	}
	t.Fatalf("the metrics lack %s", series)
	return ""
}

// TestDriverRestart is the acceptance check of the node service, with the driver as a process
// of its own that gets its credential from a ServiceAccount's Secret and runs git. A volume
// outlives the driver process that published it, and the driver that starts next gives the same
// volume to a second pod from the files on the node, without cloning anything.
func TestDriverRestart(t *testing.T) {
	mounttest.Require(t)
	repo := gittest.Repositories(t)[0]
	server := gittest.Credentials(t)[0]
	ns := kubetest.Namespace(t)
	client := kubetest.Client(t).CoreV1()
	callCtx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	_, err := client.Secrets(ns).Create(callCtx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "git-server", Annotations: map[string]string{credentials.AnnotationPrefix + "0": server.URL}},
		Type:       corev1.SecretTypeBasicAuth,
		StringData: map[string]string{corev1.BasicAuthUsernameKey: server.Username, corev1.BasicAuthPasswordKey: server.Password},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ServiceAccounts(ns).Create(callCtx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: "reader"},
		Secrets:    []corev1.ObjectReference{{Name: "git-server"}},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfig, kubetest.KubeConfig(t), 0o600); err != nil {
		t.Fatal(err)
	}

	o := testOptions(t)
	o.metricsAddress = freeAddress(t)
	args := []string{
		"-endpoint=" + o.endpoint, "-node-id=node-1", "-driver-name=gitlfs-csi", "-store=" + o.storePath,
		"-kubeconfig=" + kubeconfig, "-metrics-address=" + o.metricsAddress,
	}
	conn, err := grpc.NewClient(o.endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	node := csipb.NewNodeClient(conn)

	// The pods' directories, as the kubelet prepares them: the parent of each target exists.
	pods := t.TempDir()
	targets := []string{filepath.Join(pods, "pod-1", "mount"), filepath.Join(pods, "pod-2", "mount")}
	for _, target := range targets {
		if err := os.Mkdir(filepath.Dir(target), 0o750); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := mount.Unmount(target); err != nil {
				t.Error(err)
			}
		})
	}
	// The commit at the tip has files in LFS.
	const volumeID = "pvc-7f3c1a52-8a4e-4d1b-9b0a-0d6c5e4f3a21"
	clones := func(result string) string {
		t.Helper()
		return metric(t, o.metricsAddress, `gitlfs_csi_clone_duration_seconds_count{result="`+result+`"}`)
	}

	// The first driver clones the volume and publishes it for the first pod. The kubelet calls
	// again for as long as the answer is ABORTED.
	first := startDriver(t, args)
	for {
		_, err = node.NodePublishVolume(callCtx, publishRequest(volumeID, targets[0], ns, "pod-1", repo.URL, repo.Tip), grpc.WaitForReady(true))
		if status.Code(err) != codes.Aborted {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	want := files(t, targets[0])
	if len(want) == 0 {
		t.Fatal("the first pod's volume is empty")
	}
	if info, err := os.Stat(filepath.Join(targets[0], "data", "large-1024.bin")); err != nil || info.Size() != 1024 {
		t.Fatalf("the file from LFS: %v, %v", info, err)
	}
	if got := clones("success"); got != "1" {
		t.Fatalf("the first driver reports %s successful clones, want 1", got)
	}
	stopDriver(t, first)

	// The volume is still there with the driver gone.
	if got := mounttest.Count(t, targets[0]); got != 1 {
		t.Fatalf("%d mounts at the first target after the driver stopped, want 1", got)
	}
	if got := files(t, targets[0]); !slices.Equal(got, want) {
		t.Fatalf("the first pod's volume shows %d files after the driver stopped, want %d", len(got), len(want))
	}
	content, err := os.ReadFile(filepath.Join(targets[0], want[0]))
	if err != nil {
		t.Fatalf("reading a file of the volume after the driver stopped: %v", err)
	}
	trees, err := filepath.Glob(filepath.Join(o.storePath, "volumes", "*", "tree"))
	if err != nil || len(trees) != 1 {
		t.Fatalf("files of the volume in the store: %v, %v", trees, err)
	}
	before, err := os.Stat(trees[0])
	if err != nil {
		t.Fatal(err)
	}

	// The second driver finds the volume's files in its store: one call publishes the volume
	// for the second pod, and nothing is cloned.
	second := startDriver(t, args)
	if _, err := node.NodePublishVolume(callCtx, publishRequest(volumeID, targets[1], ns, "pod-2", repo.URL, repo.Tip), grpc.WaitForReady(true)); err != nil {
		t.Fatalf("second pod: %v", err)
	}
	if got := files(t, targets[1]); !slices.Equal(got, want) {
		t.Fatalf("the second pod's volume shows %d files, want %d", len(got), len(want))
	}
	for _, result := range []string{"success", "failure"} {
		if got := clones(result); got != "0" {
			t.Fatalf("the second driver reports %s clones with result %s, want 0", got, result)
		}
	}
	if got := metric(t, o.metricsAddress, "gitlfs_csi_store_volumes"); got != "1" {
		t.Fatalf("the second driver counts %s volumes, want 1", got)
	}
	after, err := os.Stat(trees[0])
	if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("the files in the store changed across the restart: %v", err)
	}
	// The first pod's volume was not disturbed by the second driver either.
	again, err := os.ReadFile(filepath.Join(targets[0], want[0]))
	if err != nil || string(again) != string(content) {
		t.Fatalf("the first pod's volume changed: %v", err)
	}

	// The second driver unpublishes the volume for both pods, the one it did not publish for
	// included, and the store is empty afterwards.
	for _, target := range targets {
		if _, err := node.NodeUnpublishVolume(callCtx, &csipb.NodeUnpublishVolumeRequest{VolumeId: volumeID, TargetPath: target}); err != nil {
			t.Fatalf("unpublishing at %s: %v", target, err)
		}
		if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the target %s is still there: %v", target, err)
		}
	}
	if got := metric(t, o.metricsAddress, "gitlfs_csi_store_volumes"); got != "0" {
		t.Fatalf("%s volumes left in the store, want 0", got)
	}
	stopDriver(t, second)
}
