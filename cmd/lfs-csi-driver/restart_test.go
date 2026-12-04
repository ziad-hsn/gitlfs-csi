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

	"github.com/ziad-hsn/gitlfs-csi/internal/mount"
	"github.com/ziad-hsn/gitlfs-csi/internal/mount/mounttest"
	"github.com/ziad-hsn/gitlfs-csi/internal/repository/repositorytest"
	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// The test talks to a real Git server and a real LFS server. A missing variable is a failure,
// not a skip.
func mustEnv(t testing.TB, key string) string {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		t.Fatalf("environment variable %s is required (tests use real servers)", key)
	}
	return v
}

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

// publishRequest is the request the kubelet sends for an inline ephemeral volume.
func publishRequest(volumeID, target, repo, revision string) *csipb.NodePublishVolumeRequest {
	return &csipb.NodePublishVolumeRequest{
		VolumeId:   volumeID,
		TargetPath: target,
		Readonly:   true,
		VolumeCapability: &csipb.VolumeCapability{
			AccessType: &csipb.VolumeCapability_Mount{Mount: &csipb.VolumeCapability_MountVolume{}},
			AccessMode: &csipb.VolumeCapability_AccessMode{Mode: csipb.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		},
		VolumeContext: map[string]string{
			"repository":                       repo,
			"revision":                         revision,
			"csi.storage.k8s.io/ephemeral":     "true",
			"csi.storage.k8s.io/pod.namespace": "ml",
			"csi.storage.k8s.io/pod.name":      "restart-pod",
			"csi.storage.k8s.io/pod.uid":       "7f3c1a52-8a4e-4d1b-9b0a-0d6c5e4f3a21",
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

// TestDriverRestart is the acceptance check of the node service. A volume outlives the driver
// process that published it, and the driver that starts next serves a second volume of the same
// commit from its store without fetching anything.
func TestDriverRestart(t *testing.T) {
	mounttest.Require(t)
	gitURL, commit := mustEnv(t, "LFSCSI_TEST_GIT_URL"), mustEnv(t, "LFSCSI_TEST_NON_TIP_COMMITS")
	commit, _, _ = strings.Cut(commit, ",")
	repo := repositorytest.CreateRepository(t, gitURL,
		transport.Credentials{Username: mustEnv(t, "LFSCSI_TEST_GIT_USERNAME"), Password: mustEnv(t, "LFSCSI_TEST_GIT_PASSWORD")},
		transport.Credentials{Username: mustEnv(t, "LFSCSI_TEST_LFS_USERNAME"), Password: mustEnv(t, "LFSCSI_TEST_LFS_PASSWORD")},
		"ml")
	repositorytest.EnsureNamespace(t, "ml")
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfig, repositorytest.KubeConfig(t), 0o600); err != nil {
		t.Fatal(err)
	}

	o := testOptions(t)
	o.metricsAddress = freeAddress(t)
	args := []string{
		"-endpoint=" + o.endpoint, "-node-id=node-1", "-driver-name=gitlfs-csi", "-store=" + o.storePath,
		"-namespace=" + repositorytest.Namespace, "-kubeconfig=" + kubeconfig, "-metrics-address=" + o.metricsAddress,
	}
	conn, err := grpc.NewClient(o.endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	node := csipb.NewNodeClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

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

	// The first driver fetches the commit and publishes the first volume. The kubelet calls
	// again for as long as the answer is ABORTED.
	first := startDriver(t, args)
	for {
		_, err = node.NodePublishVolume(ctx, publishRequest("volume-1", targets[0], repo, commit), grpc.WaitForReady(true))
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
		t.Fatal("the first volume is empty")
	}
	if got := metric(t, o.metricsAddress, `gitlfs_csi_fetch_duration_seconds_count{result="success"}`); got != "1" {
		t.Fatalf("the first driver reports %s successful fetches, want 1", got)
	}
	stopDriver(t, first)

	// The volume is still there with the driver gone.
	if got := mounttest.Count(t, targets[0]); got != 1 {
		t.Fatalf("%d mounts at the first target after the driver stopped, want 1", got)
	}
	if got := files(t, targets[0]); !slices.Equal(got, want) {
		t.Fatalf("the first volume shows %d files after the driver stopped, want %d", len(got), len(want))
	}
	content, err := os.ReadFile(filepath.Join(targets[0], want[0]))
	if err != nil {
		t.Fatalf("reading a file of the first volume after the driver stopped: %v", err)
	}
	trees, err := filepath.Glob(filepath.Join(o.storePath, "trees", "*", commit))
	if err != nil || len(trees) != 1 {
		t.Fatalf("trees of the commit in the store: %v, %v", trees, err)
	}
	before, err := os.Stat(trees[0])
	if err != nil {
		t.Fatal(err)
	}

	// The second driver finds the tree in its store: one call publishes the second volume, and
	// nothing is fetched.
	second := startDriver(t, args)
	if _, err := node.NodePublishVolume(ctx, publishRequest("volume-2", targets[1], repo, commit), grpc.WaitForReady(true)); err != nil {
		t.Fatalf("second volume: %v", err)
	}
	if got := files(t, targets[1]); !slices.Equal(got, want) {
		t.Fatalf("the second volume shows %d files, want %d", len(got), len(want))
	}
	for _, result := range []string{"success", "failure"} {
		if got := metric(t, o.metricsAddress, `gitlfs_csi_fetch_duration_seconds_count{result="`+result+`"}`); got != "0" {
			t.Fatalf("the second driver reports %s fetches with result %s, want 0", got, result)
		}
	}
	if got := metric(t, o.metricsAddress, "gitlfs_csi_store_volumes"); got != "2" {
		t.Fatalf("the second driver counts %s volumes, want 2", got)
	}
	after, err := os.Stat(trees[0])
	if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("the tree in the store changed across the restart: %v", err)
	}
	// The first volume was not disturbed by the second driver either.
	again, err := os.ReadFile(filepath.Join(targets[0], want[0]))
	if err != nil || string(again) != string(content) {
		t.Fatalf("the first volume changed: %v", err)
	}

	// The second driver unpublishes both volumes, the one it did not publish included, and the
	// store is empty afterwards.
	for i, target := range targets {
		volumeID := []string{"volume-1", "volume-2"}[i]
		if _, err := node.NodeUnpublishVolume(ctx, &csipb.NodeUnpublishVolumeRequest{VolumeId: volumeID, TargetPath: target}); err != nil {
			t.Fatalf("unpublishing %s: %v", volumeID, err)
		}
		if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the target of %s is still there: %v", volumeID, err)
		}
	}
	if got := metric(t, o.metricsAddress, "gitlfs_csi_store_trees"); got != "0" {
		t.Fatalf("%s trees left in the store, want 0", got)
	}
	stopDriver(t, second)
}
