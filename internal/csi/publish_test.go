package csi

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ziad-hsn/gitlfs-csi/internal/mount/mounttest"
	"github.com/ziad-hsn/gitlfs-csi/internal/repository"
	"github.com/ziad-hsn/gitlfs-csi/internal/repository/repositorytest"
	"github.com/ziad-hsn/gitlfs-csi/internal/store"
)

// publish calls NodePublishVolume the way the kubelet does: again for as long as the answer is
// ABORTED. It returns the first other answer.
func publish(t *testing.T, node csipb.NodeClient, req *csipb.NodePublishVolumeRequest) error {
	t.Helper()
	deadline := time.Now().Add(10 * time.Minute)
	for {
		_, err := node.NodePublishVolume(testCtx(t), req)
		if status.Code(err) != codes.Aborted {
			return err
		}
		if time.Now().After(deadline) {
			t.Fatalf("still fetching after ten minutes: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestNodePublishVolume(t *testing.T) {
	s, root := fetchedStore(t)
	node, _ := startNode(t, s, time.Minute)
	repo, commit := testRepository(t, "ml", "batch"), smallCommit(t)
	target := targetPath(t)
	req := publishRequest("publish-1", target, repo, commit, "ml")

	if _, err := node.NodePublishVolume(testCtx(t), req); err != nil {
		t.Fatal(err)
	}
	tree, err := store.TreeOf(mustEnv(t, "LFSCSI_TEST_GIT_URL"), commit)
	if err != nil {
		t.Fatal(err)
	}
	treeDir, err := s.TreePath(tree)
	if err != nil {
		t.Fatal(err)
	}
	want := listing(t, treeDir)
	if got := listing(t, target); len(want) == 0 || !slices.Equal(got, want) {
		t.Fatalf("the target shows %d entries, the tree has %d:\n%s\n--\n%s", len(got), len(want), strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := mounttest.Count(t, target); got != 1 {
		t.Fatalf("%d mounts at the target, want 1", got)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(target, &st); err != nil {
		t.Fatal(err)
	}
	const restricted = unix.ST_RDONLY | unix.ST_NOSUID | unix.ST_NODEV
	if uint64(st.Flags)&restricted != restricted {
		t.Fatalf("mount flags %#x lack read-only, nosuid or nodev", st.Flags)
	}
	if err := os.WriteFile(filepath.Join(target, "new"), nil, 0o644); !errors.Is(err, unix.EROFS) {
		t.Fatalf("writing into the volume: %v, want a read-only file system error", err)
	}
	if !referenced(t, root, "publish-1") {
		t.Fatal("the published volume has no reference")
	}

	// The kubelet repeats a call whose answer it did not get.
	if _, err := node.NodePublishVolume(testCtx(t), req); err != nil {
		t.Fatalf("repeated call: %v", err)
	}
	if got := mounttest.Count(t, target); got != 1 || !referenced(t, root, "publish-1") {
		t.Fatalf("after a repeated call: %d mounts, want 1 and a reference", got)
	}

	// A second pod, in another allowed namespace, gets the same tree.
	second := targetPath(t)
	if _, err := node.NodePublishVolume(testCtx(t), publishRequest("publish-2", second, repo, commit, "batch")); err != nil {
		t.Fatalf("second volume: %v", err)
	}
	if got := listing(t, second); !slices.Equal(got, want) {
		t.Fatalf("the second target shows %d entries, want %d", len(got), len(want))
	}
	if !referenced(t, root, "publish-1") || !referenced(t, root, "publish-2") {
		t.Fatal("one of the two volumes has no reference")
	}
}

// A call that ends while the fetch runs answers ABORTED, the fetch goes on, and a later call
// mounts the tree.
func TestNodePublishVolumeWhileFetching(t *testing.T) {
	s, root := openStore(t)
	impatient, _ := startNode(t, s, time.Nanosecond)
	patient, _ := startNode(t, s, time.Minute)
	target := targetPath(t)
	req := forPod(publishRequest("volume-1", target, testRepository(t, "ml"), smallCommit(t), "ml"), "waiting-pod")
	check := func(when string, mounted int) {
		t.Helper()
		if got := mounttest.Count(t, target); got != mounted || !referenced(t, root, "volume-1") {
			t.Fatalf("%s: %d mounts, want %d and a reference", when, got, mounted)
		}
	}

	// The publish wait is over before the fetch.
	_, err := impatient.NodePublishVolume(testCtx(t), req)
	if status.Code(err) != codes.Aborted {
		t.Fatalf("want ABORTED while the fetch runs, got %v", err)
	}
	// The kubelet calls again or unpublishes, so the volume keeps its reference.
	check("after the publish wait", 0)

	// The caller has less time left than the reply margin, so the call does not wait at all.
	ctx, cancel := context.WithTimeout(context.Background(), replyMargin-time.Second)
	defer cancel()
	_, err = patient.NodePublishVolume(ctx, req)
	if status.Code(err) != codes.Aborted {
		t.Fatalf("want ABORTED for a caller that is about to give up, got %v", err)
	}
	check("after a call without time", 0)

	if err := publish(t, patient, req); err != nil {
		t.Fatal(err)
	}
	check("after the fetch", 1)
	if entries := listing(t, target); len(entries) == 0 {
		t.Fatal("the volume is empty")
	}

	// The pod was told once that its commit is being fetched, however often the kubelet called,
	// and once that it has been fetched.
	found := waitForEvents(t, "ml", "waiting-pod", "Fetching", "Fetched")
	for _, e := range found {
		if e.Type != corev1.EventTypeNormal || e.Action != "Fetch" || e.ReportingController != "gitlfs-csi" ||
			string(e.Regarding.UID) != req.VolumeContext[ctxPodUID] || !strings.Contains(e.Note, smallCommit(t)) {
			t.Fatalf("event %s: %+v", e.Reason, e)
		}
	}

	// The volume was the only one that used the tree, so unpublishing it empties the store.
	if _, err := patient.NodeUnpublishVolume(testCtx(t), unpublishRequest("volume-1", target)); err != nil {
		t.Fatal(err)
	}
	gone(t, root, "volume-1", target)
	for _, dir := range []string{"trees", "objects/sha256", "refs", "tmp/objects", "tmp/trees"} {
		if left := listing(t, filepath.Join(root, dir)); len(left) != 0 {
			t.Fatalf("%s is not empty after the last volume: %v", dir, left)
		}
	}
}

// Two calls for one volume do not run at the same time.
func TestNodePublishVolumeBusy(t *testing.T) {
	s, root := fetchedStore(t)
	node, service := startNode(t, s, time.Minute)
	target := targetPath(t)
	req := publishRequest("busy-1", target, testRepository(t, "ml"), smallCommit(t), "ml")

	release, ok := service.claim("busy-1")
	if !ok {
		t.Fatal("the volume is taken before any call")
	}
	_, err := node.NodePublishVolume(testCtx(t), req)
	if status.Code(err) != codes.Aborted || !strings.Contains(err.Error(), "another call") {
		t.Fatalf("want ABORTED for a busy volume, got %v", err)
	}
	if referenced(t, root, "busy-1") || mounttest.Count(t, target) != 0 {
		t.Fatal("the refused call left a reference or a mount")
	}
	release()
	if _, err := node.NodePublishVolume(testCtx(t), req); err != nil {
		t.Fatalf("after the other call ended: %v", err)
	}
}

func TestNodePublishVolumeRejects(t *testing.T) {
	s, root := fetchedStore(t)
	node, _ := startNode(t, s, time.Minute)
	repo, commit := testRepository(t, "ml"), smallCommit(t)

	// An LFSRepository whose Secret does not exist.
	broken := "models-without-secret"
	repositorytest.Create(t, &repository.LFSRepository{
		ObjectMeta: metav1.ObjectMeta{Name: broken},
		Spec: repository.Spec{
			Git:               repository.Git{URL: mustEnv(t, "LFSCSI_TEST_GIT_URL"), CredentialsSecretRef: &repository.SecretRef{Name: "absent"}},
			AllowedNamespaces: []string{"ml"},
		},
	})

	type request = csipb.NodePublishVolumeRequest
	tests := []struct {
		name   string
		mutate func(*request)
		code   codes.Code
		want   string
	}{
		{"no volume id", func(r *request) { r.VolumeId = "" }, codes.InvalidArgument, "volume id"},
		{"no target path", func(r *request) { r.TargetPath = "" }, codes.InvalidArgument, "target path"},
		{"relative target path", func(r *request) { r.TargetPath = "pods/mount" }, codes.InvalidArgument, "target path"},
		{"no capability", func(r *request) { r.VolumeCapability = nil }, codes.InvalidArgument, "volume capability"},
		{"block volume", func(r *request) {
			r.VolumeCapability.AccessType = &csipb.VolumeCapability_Block{Block: &csipb.VolumeCapability_BlockVolume{}}
		}, codes.InvalidArgument, "block"},
		{"fsType", func(r *request) { r.VolumeCapability.GetMount().FsType = "ext4" }, codes.InvalidArgument, "fsType"},
		{"mount options", func(r *request) { r.VolumeCapability.GetMount().MountFlags = []string{"noatime"} }, codes.InvalidArgument, "mount options"},
		{"writable", func(r *request) { r.Readonly = false }, codes.InvalidArgument, "read-only"},
		{"persistent volume", func(r *request) { delete(r.VolumeContext, ctxEphemeral) }, codes.InvalidArgument, "ephemeral"},
		{"no repository", func(r *request) { delete(r.VolumeContext, AttrRepository) }, codes.InvalidArgument, AttrRepository},
		{"no revision", func(r *request) { delete(r.VolumeContext, AttrRevision) }, codes.InvalidArgument, AttrRevision},
		{"branch name", func(r *request) { r.VolumeContext[AttrRevision] = "main" }, codes.InvalidArgument, "commit id"},
		{"unknown attribute", func(r *request) { r.VolumeContext["url"] = "https://git.example.test/x.git" }, codes.InvalidArgument, "unknown volume attributes"},
		{"no pod namespace", func(r *request) { delete(r.VolumeContext, ctxPodNS) }, codes.InvalidArgument, "podInfoOnMount"},
		{"repository does not exist", func(r *request) { r.VolumeContext[AttrRepository] = "no-such-repository" }, codes.NotFound, "no-such-repository"},
		{"namespace not allowed", func(r *request) { r.VolumeContext[ctxPodNS] = "other" }, codes.PermissionDenied, `"other"`},
		{"repository without its Secret", func(r *request) { r.VolumeContext[AttrRepository] = broken }, codes.FailedPrecondition, "absent"},
		{"commit the server does not have", func(r *request) { r.VolumeContext[AttrRevision] = strings.Repeat("ab", 20) }, codes.NotFound, "the Git server does not have the commit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := targetPath(t)
			req := publishRequest("rejected-1", target, repo, commit, "ml")
			tt.mutate(req)
			err := publish(t, node, req)
			if status.Code(err) != tt.code || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("want %s mentioning %q, got %v", tt.code, tt.want, err)
			}
			for _, secret := range []string{mustEnv(t, "LFSCSI_TEST_GIT_PASSWORD"), mustEnv(t, "LFSCSI_TEST_LFS_PASSWORD"), mustEnv(t, "LFSCSI_TEST_GIT_URL")} {
				if strings.Contains(err.Error(), secret) {
					t.Fatal("the error contains a credential or the repository's URL")
				}
			}
			// The kubelet forgets a volume after such an answer, so nothing may be left of it.
			if referenced(t, root, "rejected-1") {
				t.Fatal("the rejected volume has a reference")
			}
			if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the target exists after a rejected call: %v", err)
			}
		})
	}
}

// A failure after the tree is ready leaves no reference either.
func TestNodePublishVolumeMountFails(t *testing.T) {
	mounttest.Require(t)
	s, root := fetchedStore(t)
	node, _ := startNode(t, s, time.Minute)
	// The kubelet creates the parent of the target; here it is missing.
	target := filepath.Join(t.TempDir(), "missing", "mount")
	_, err := node.NodePublishVolume(testCtx(t), publishRequest("unmountable-1", target, testRepository(t, "ml"), smallCommit(t), "ml"))
	if status.Code(err) != codes.Internal {
		t.Fatalf("want INTERNAL, got %v", err)
	}
	if referenced(t, root, "unmountable-1") {
		t.Fatal("the volume that could not be mounted has a reference")
	}
	// What other volumes use is still there.
	if !referenced(t, root, "kept-by-the-tests") {
		t.Fatal("the reference of another volume is gone")
	}
}

// What the real servers answer is told apart, and what they send goes to the log, not into the
// message.
func TestNodePublishVolumeServerErrors(t *testing.T) {
	s, root := fetchedStore(t)
	var logged lockedBuffer
	node, _ := startNodeLogging(t, s, time.Minute, &logged)
	gitURL, username, password := mustEnv(t, "LFSCSI_TEST_GIT_URL"), mustEnv(t, "LFSCSI_TEST_GIT_USERNAME"), mustEnv(t, "LFSCSI_TEST_GIT_PASSWORD")
	parsed, err := url.Parse(gitURL)
	if err != nil {
		t.Fatal(err)
	}
	// A commit the store does not hold, so that every call goes to the server.
	absent := strings.Repeat("cd", 20)

	tests := []struct {
		name              string
		gitURL, gitSecret string
		code              codes.Code
		message, logged   string
		stays             bool
	}{
		{"wrong password", gitURL, "wrong", codes.Unauthenticated, "the Git server answered HTTP 401 (Unauthorized) to the info/refs request", "401", false},
		{"repository the server does not have", strings.TrimSuffix(gitURL, ".git") + "-absent.git", password, codes.NotFound, "the Git server answered HTTP 404 (Not Found) to the info/refs request", "404", false},
		{"commit the server does not have", gitURL, password, codes.NotFound, "the Git server does not have the commit", "not our ref", false},
		// Nothing listens on the discard port.
		{"server that cannot be reached", "http://127.0.0.1:9/models.git", password, codes.Unavailable, "the Git server could not be reached", "connection refused", true},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			volumeID, target := fmt.Sprintf("server-error-%d", i), targetPath(t)
			repo := createRepository(t, tt.gitURL, username, tt.gitSecret, "ml")
			before := len(logged.String())
			_, err := node.NodePublishVolume(testCtx(t), publishRequest(volumeID, target, repo, absent, "ml"))
			if status.Code(err) != tt.code || !strings.Contains(err.Error(), tt.message) {
				t.Fatalf("want %s with %q, got %v", tt.code, tt.message, err)
			}
			for _, private := range []string{password, parsed.Host, parsed.Hostname(), "127.0.0.1", "://"} {
				if strings.Contains(err.Error(), private) {
					t.Fatalf("the message contains %q: %v", private, err)
				}
			}
			// The log has the cause in the server's or the system's own words, and the volume.
			if entry := logged.String()[before:]; !strings.Contains(entry, tt.logged) || !strings.Contains(entry, volumeID) {
				t.Fatalf("the log lacks %q or the volume: %s", tt.logged, entry)
			}
			if strings.Contains(logged.String(), password) {
				t.Fatal("the log contains the password")
			}
			if referenced(t, root, volumeID) != tt.stays {
				t.Fatalf("reference present: %v, want %v", !tt.stays, tt.stays)
			}
			// After an answer that leaves the volume in doubt, the kubelet unpublishes it.
			if _, err := node.NodeUnpublishVolume(testCtx(t), unpublishRequest(volumeID, target)); err != nil {
				t.Fatal(err)
			}
			gone(t, root, volumeID, target)
		})
	}
}

// A pod whose commit is in the store gets no event. A pod whose commit cannot be fetched is told
// that the fetch began and why it failed, in the words of the gRPC message.
func TestNodePublishVolumeEvents(t *testing.T) {
	s, _ := fetchedStore(t)
	node, _ := startNode(t, s, time.Minute)
	repo := testRepository(t, "ml")

	served := forPod(publishRequest("events-served", targetPath(t), repo, smallCommit(t), "ml"), "served-pod")
	if _, err := node.NodePublishVolume(testCtx(t), served); err != nil {
		t.Fatal(err)
	}
	failing := forPod(publishRequest("events-failing", targetPath(t), repo, strings.Repeat("ef", 20), "ml"), "failing-pod")
	_, err := node.NodePublishVolume(testCtx(t), failing)
	if status.Code(err) != codes.NotFound {
		t.Fatalf("want NOT_FOUND for a commit the server does not have, got %v", err)
	}

	found := waitForEvents(t, "ml", "failing-pod", "Fetching", "FetchFailed")
	failed := found[1]
	if failed.Type != corev1.EventTypeWarning || !strings.Contains(failed.Note, "the Git server does not have the commit") || strings.Contains(failed.Note, "://") {
		t.Fatalf("FetchFailed event: %s %q", failed.Type, failed.Note)
	}
	// The events of the failing pod have arrived, so one for the other pod would have too.
	if found := podEvents(t, "ml", "served-pod"); len(found) != 0 {
		t.Fatalf("a pod whose commit was in the store got events: %+v", found)
	}

	// The next call for the same volume tells the pod again: the wait ended with the failure.
	if _, err := node.NodePublishVolume(testCtx(t), failing); status.Code(err) != codes.NotFound {
		t.Fatalf("second call: %v", err)
	}
	if n := len(podEvents(t, "ml", "failing-pod")); n < 2 {
		t.Fatalf("%d events on the failing pod", n)
	}
}
