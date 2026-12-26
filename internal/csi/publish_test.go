package csi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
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

	"github.com/ziad-hsn/gitlfs-csi/internal/credentials"
	"github.com/ziad-hsn/gitlfs-csi/internal/git/gittest"
	"github.com/ziad-hsn/gitlfs-csi/internal/mount/mounttest"
	"github.com/ziad-hsn/gitlfs-csi/internal/settings"
)

// readOnlyMount fails the test unless target is one mount that nothing can be written to.
func readOnlyMount(t *testing.T, target string) {
	t.Helper()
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
}

func TestNodePublishVolume(t *testing.T) {
	s := openStore(t)
	node, _ := startNode(t, s, time.Minute)
	ns := testNamespace(t)
	target := targetPath(t)
	req := publishRequest("publish-1", target, ns, smallVolume(t))

	if _, err := node.NodePublishVolume(testCtx(t), req); err != nil {
		t.Fatal(err)
	}
	tree, ok := s.Tree("publish-1")
	if !ok {
		t.Fatal("the store has no files for the published volume")
	}
	want := listing(t, tree)
	if got := listing(t, target); len(want) == 0 || !slices.Equal(got, want) {
		t.Fatalf("the target shows %d entries, the clone has %d:\n%s\n--\n%s", len(got), len(want), strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if _, err := os.Stat(filepath.Join(target, "data", "config.json")); err != nil {
		t.Fatalf("a file of the commit: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(target, ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the volume shows git's own directory: %v", err)
	}
	readOnlyMount(t, target)
	if !s.referenced(t, "publish-1", target) {
		t.Fatal("the published volume has no reference")
	}

	// The kubelet repeats a call whose answer it did not get.
	if _, err := node.NodePublishVolume(testCtx(t), req); err != nil {
		t.Fatalf("repeated call: %v", err)
	}
	if got := mounttest.Count(t, target); got != 1 || !s.referenced(t, "publish-1", target) {
		t.Fatalf("after a repeated call: %d mounts, want 1 and a reference", got)
	}
	if got := s.clones.done.Load(); got != 1 {
		t.Fatalf("%d clones for one volume, want 1", got)
	}

	// The inline volume of another pod has an id of its own and is cloned for itself.
	second := targetPath(t)
	if _, err := node.NodePublishVolume(testCtx(t), publishRequest("publish-2", second, testNamespace(t), smallVolume(t))); err != nil {
		t.Fatalf("second volume: %v", err)
	}
	if got := listing(t, second); !slices.Equal(got, want) {
		t.Fatalf("the second target shows %d entries, want %d", len(got), len(want))
	}
	if got := s.clones.done.Load(); got != 2 {
		t.Fatalf("%d clones for two volumes, want 2", got)
	}
}

// What a volume shows can be a commit, a branch, a tag, or a commit that has to be on a branch.
func TestWhatAVolumeShows(t *testing.T) {
	s := openStore(t)
	node, _ := startNode(t, s, time.Minute)
	ns := testNamespace(t)
	for _, repo := range gittest.Repositories(t) {
		older := repo.NonTip[0]
		for name, attributes := range map[string]map[string]string{
			"commit":            {settings.Commit: repo.Tip},
			"branch":            {settings.Branch: "main"},
			"tag":               {settings.Tag: "light"},
			"tag with a object": {settings.Tag: "annotated"},
			"commit on branch":  {settings.Commit: older, settings.Branch: "main"},
			"with its settings": {settings.Commit: older, settings.NoProgress: "10m", settings.LFSURL: repo.URL + "/info/lfs"},
		} {
			t.Run(repo.Name+"/"+name, func(t *testing.T) {
				target := targetPath(t)
				attributes[settings.Repository] = repo.URL
				volumeID := "shows-" + repo.Name + "-" + name
				if err := publish(node, publishRequest(volumeID, target, ns, attributes)); err != nil {
					t.Fatal(err)
				}
				// The tip has files in LFS and a list of their checksums; the older commits do not.
				_, err := os.Stat(filepath.Join(target, "data", "SHA256SUMS"))
				atTip := attributes[settings.Commit] != older && attributes[settings.Tag] != "annotated"
				if atTip != (err == nil) {
					t.Fatalf("the volume is at the tip: %v, want %v (%v)", err == nil, atTip, err)
				}
				if info, err := os.Stat(filepath.Join(target, "data", "large-1024.bin")); atTip && (err != nil || info.Size() != 1024) {
					t.Fatalf("the file from LFS: %v, %v", info, err)
				}
				readOnlyMount(t, target)
			})
		}
	}
}

// A PersistentVolume that several pods of a node use is cloned once and published once for
// each pod. Its files stay until the last of them is gone.
func TestOneVolumeForSeveralPods(t *testing.T) {
	s := openStore(t)
	node, service := startNode(t, s, time.Minute)
	ns := testNamespace(t)
	const volumeID = "pvc-0b0c1a7e-5f3c-4c4e-9d0b-1f1d9f4d2a11"
	targets := []string{targetPath(t), targetPath(t), targetPath(t)}

	// The kubelet's calls for the pods overlap; none is turned away for another.
	answers := make(chan error, len(targets))
	for i, target := range targets {
		req := forPod(persistent(publishRequest(volumeID, target, ns, smallVolume(t))), fmt.Sprintf("shared-pod-%d", i))
		go func() {
			_, err := node.NodePublishVolume(testCtx(t), req)
			answers <- err
		}()
	}
	for range targets {
		if err := <-answers; err != nil {
			t.Fatal(err)
		}
	}
	if got := s.clones.done.Load(); got != 1 {
		t.Fatalf("%d clones for one volume in three pods, want 1", got)
	}
	want := listing(t, targets[0])
	for _, target := range targets {
		readOnlyMount(t, target)
		if got := listing(t, target); len(want) == 0 || !slices.Equal(got, want) || !s.referenced(t, volumeID, target) {
			t.Fatalf("target %s: %d entries, want %d and a reference", target, len(got), len(want))
		}
	}

	// A call that is running for one pod does not hold up the call for another.
	release, ok := service.claim(volumeID, targets[0])
	if !ok {
		t.Fatal("the volume is taken at its first target while no call runs")
	}
	fourth := targetPath(t)
	_, err := node.NodePublishVolume(testCtx(t), persistent(publishRequest(volumeID, fourth, ns, smallVolume(t))))
	release()
	if err != nil {
		t.Fatalf("a fourth pod while a call for the first runs: %v", err)
	}
	targets = append(targets, fourth)

	// Pods go one by one. The files stay for the ones that are left.
	for i, target := range targets {
		if _, err := node.NodeUnpublishVolume(testCtx(t), unpublishRequest(volumeID, target)); err != nil {
			t.Fatal(err)
		}
		gone(t, s, volumeID, target)
		for _, left := range targets[i+1:] {
			if got := listing(t, left); !slices.Equal(got, want) {
				t.Fatalf("after pod %d went, another pod's volume shows %d entries, want %d", i, len(got), len(want))
			}
		}
	}
	s.empty(t)
	if got := s.clones.done.Load(); got != 1 {
		t.Fatalf("%d clones in all, want 1", got)
	}
}

// A call that ends while the clone runs answers ABORTED, the clone goes on, and a later call
// mounts the files.
func TestNodePublishVolumeWhileCloning(t *testing.T) {
	s := openStore(t)
	impatient, _ := startNode(t, s, time.Nanosecond)
	patient, _ := startNode(t, s, time.Minute)
	ns := testNamespace(t)
	target := targetPath(t)
	attributes := smallVolume(t)
	req := forPod(publishRequest("volume-1", target, ns, attributes), "waiting-pod")
	check := func(when string, mounted int) {
		t.Helper()
		if got := mounttest.Count(t, target); got != mounted || !s.referenced(t, "volume-1", target) {
			t.Fatalf("%s: %d mounts, want %d and a reference", when, got, mounted)
		}
	}

	// The publish wait is over before the clone.
	_, err := impatient.NodePublishVolume(testCtx(t), req)
	if status.Code(err) != codes.Aborted {
		t.Fatalf("want ABORTED while the clone runs, got %v", err)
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

	if err := publish(patient, req); err != nil {
		t.Fatal(err)
	}
	check("after the clone", 1)
	if entries := listing(t, target); len(entries) == 0 {
		t.Fatal("the volume is empty")
	}
	if got := s.clones.done.Load(); got != 1 {
		t.Fatalf("%d clones, want the one the first call started", got)
	}

	// The pod was told once that its volume is being cloned, however often the kubelet called,
	// and once that it has been cloned.
	found := waitForEvents(t, ns, "waiting-pod", "Cloning", "Cloned")
	for _, e := range found {
		if e.Type != corev1.EventTypeNormal || e.Action != "Clone" || e.ReportingController != "gitlfs-csi" ||
			string(e.Regarding.UID) != req.VolumeContext[ctxPodUID] ||
			!strings.Contains(e.Note, attributes[settings.Commit]) || !strings.Contains(e.Note, attributes[settings.Repository]) {
			t.Fatalf("event %s: %+v", e.Reason, e)
		}
	}

	// The volume had one reference, so unpublishing it empties the store.
	if _, err := patient.NodeUnpublishVolume(testCtx(t), unpublishRequest("volume-1", target)); err != nil {
		t.Fatal(err)
	}
	gone(t, s, "volume-1", target)
	s.empty(t)
}

// Two calls for one volume at one target path do not run at the same time.
func TestNodePublishVolumeBusy(t *testing.T) {
	s := openStore(t)
	node, service := startNode(t, s, time.Minute)
	target := targetPath(t)
	req := publishRequest("busy-1", target, testNamespace(t), smallVolume(t))

	release, ok := service.claim("busy-1", target)
	if !ok {
		t.Fatal("the volume is taken before any call")
	}
	_, err := node.NodePublishVolume(testCtx(t), req)
	if status.Code(err) != codes.Aborted || !strings.Contains(err.Error(), "another call") {
		t.Fatalf("want ABORTED for a busy volume, got %v", err)
	}
	if s.referenced(t, "busy-1", target) || mounttest.Count(t, target) != 0 {
		t.Fatal("the refused call left a reference or a mount")
	}
	release()
	if _, err := node.NodePublishVolume(testCtx(t), req); err != nil {
		t.Fatalf("after the other call ended: %v", err)
	}
}

func TestNodePublishVolumeRejects(t *testing.T) {
	s := openStore(t)
	node, _ := startNode(t, s, time.Minute)
	ns := testNamespace(t)
	repo := gittest.Repositories(t)[0]
	password := gittest.Credentials(t)[0].Password
	// A ServiceAccount whose Secret names a URL no credential can be for.
	createSecret(t, ns, "unusable", "someone", "unusable-value", "git.example.test")
	createAccount(t, ns, "with-unusable-secret", "unusable")

	type request = csipb.NodePublishVolumeRequest
	set := func(key, value string) func(*request) {
		return func(r *request) { r.VolumeContext[key] = value }
	}
	unset := func(keys ...string) func(*request) {
		return func(r *request) {
			for _, key := range keys {
				delete(r.VolumeContext, key)
			}
		}
	}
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
		{"inline volume without readOnly", func(r *request) { r.Readonly = false }, codes.InvalidArgument, "readOnly: true"},
		{"claim that can be written to", func(r *request) {
			persistent(r).VolumeCapability.AccessMode.Mode = csipb.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER
		}, codes.InvalidArgument, "ReadOnlyMany"},
		{"no repository", unset(settings.Repository), codes.InvalidArgument, settings.Repository},
		{"nothing to show", unset(settings.Commit), codes.InvalidArgument, "one of commit, branch and tag"},
		{"tag and commit", set(settings.Tag, "light"), codes.InvalidArgument, "a tag cannot be combined"},
		{"commit id cut short", set(settings.Commit, repo.Tip[:12]), codes.InvalidArgument, "full commit id"},
		{"name of the repository instead of its URL", set(settings.Repository, "example"), codes.InvalidArgument, "http:// or https://"},
		{"repository over another transport", set(settings.Repository, "ssh://git.example.test/team/repo.git"), codes.InvalidArgument, "http:// or https://"},
		{"repository URL with a password", set(settings.Repository, "https://someone:planted-value@git.example.test/team/repo.git"), codes.InvalidArgument, "user name or password"},
		{"LFS URL over another transport", set(settings.LFSURL, "ftp://lfs.example.test/store"), codes.InvalidArgument, "LFS URL"},
		{"time that is no duration", set(settings.NoProgress, "soon"), codes.InvalidArgument, settings.NoProgress},
		{"time of zero", set(settings.NoProgress, "0s"), codes.InvalidArgument, settings.NoProgress},
		{"time with a fraction of a second", set(settings.NoProgress, "1500ms"), codes.InvalidArgument, "whole number of seconds"},
		{"unknown attribute", set("revision", repo.Tip), codes.InvalidArgument, "unknown volume attributes: revision"},
		{"no pod namespace", unset(ctxPodNS), codes.InvalidArgument, "podInfoOnMount"},
		{"no ServiceAccount", unset(ctxSAName), codes.InvalidArgument, "podInfoOnMount"},
		{"ServiceAccount that does not exist", set(ctxSAName, "absent"), codes.FailedPrecondition, ns + "/absent does not exist"},
		{"Secret that cannot be used", set(ctxSAName, "with-unusable-secret"), codes.FailedPrecondition, ns + "/unusable, annotation " + credentials.AnnotationPrefix + "0"},
		{"ServiceAccount without a credential for the server", set(ctxSAName, accountPlain), codes.Unauthenticated, "Secrets of the ServiceAccount hold none"},
		{"commit the repository does not have", set(settings.Commit, strings.Repeat("ab", 20)), codes.NotFound, "the repository does not have the commit"},
		{"branch the repository does not have", func(r *request) {
			unset(settings.Commit)(r)
			set(settings.Branch, "no-such-branch")(r)
		}, codes.NotFound, "no such branch or tag: refs/heads/no-such-branch"},
		{"tag the repository does not have", func(r *request) {
			unset(settings.Commit)(r)
			set(settings.Tag, "no-such-tag")(r)
		}, codes.NotFound, "no such branch or tag: refs/tags/no-such-tag"},
		{"commit that is not on the branch", func(r *request) {
			set(settings.Commit, repo.Tip)(r)
			set(settings.Branch, "moving")(r)
		}, codes.FailedPrecondition, "the commit is not on the branch"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := targetPath(t)
			req := publishRequest("rejected-1", target, ns, smallVolume(t))
			tt.mutate(req)
			err := publish(node, req)
			if status.Code(err) != tt.code || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("want %s mentioning %q, got %v", tt.code, tt.want, err)
			}
			for _, value := range []string{password, "planted-value", "unusable-value"} {
				if strings.Contains(err.Error(), value) {
					t.Fatal("the error contains a password")
				}
			}
			// The kubelet forgets a volume after such an answer, so nothing may be left of it.
			if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the target exists after a rejected call: %v", err)
			}
			s.empty(t)
		})
	}
}

// A failure after the files are there leaves nothing of the volume either.
func TestNodePublishVolumeMountFails(t *testing.T) {
	mounttest.Require(t)
	s := openStore(t)
	node, _ := startNode(t, s, time.Minute)
	ns := testNamespace(t)
	kept := targetPath(t)
	if _, err := node.NodePublishVolume(testCtx(t), publishRequest("kept-1", kept, ns, smallVolume(t))); err != nil {
		t.Fatal(err)
	}
	// The kubelet creates the parent of the target; here it is missing.
	target := filepath.Join(t.TempDir(), "missing", "mount")
	_, err := node.NodePublishVolume(testCtx(t), publishRequest("unmountable-1", target, ns, smallVolume(t)))
	if status.Code(err) != codes.Internal {
		t.Fatalf("want INTERNAL, got %v", err)
	}
	if _, cloned := s.Tree("unmountable-1"); cloned || s.referenced(t, "unmountable-1", target) {
		t.Fatal("the volume that could not be mounted left files or a reference")
	}
	// What another volume uses is still there.
	if _, cloned := s.Tree("kept-1"); !cloned || !s.referenced(t, "kept-1", kept) || len(listing(t, kept)) == 0 {
		t.Fatal("the other volume lost its files or its reference")
	}
}

// What the real server answers is told apart, and what git says about it goes to the log, not
// into the message.
func TestNodePublishVolumeServerErrors(t *testing.T) {
	s := openStore(t)
	var logged lockedBuffer
	node, _ := startNodeLogging(t, s, time.Minute, &logged)
	ns := testNamespace(t)
	repo := gittest.Repositories(t)[0]
	server := gittest.Credentials(t)[0]
	createSecret(t, ns, "wrong-password", server.Username, "not-the-password", server.URL)
	createAccount(t, ns, "with-wrong-password", "wrong-password")
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	nothingListens := "http://" + closed.Addr().String() + "/team/repo.git"
	closed.Close()

	tests := []struct {
		name            string
		url, account    string
		code            codes.Code
		message, logged string
		stays           bool
	}{
		{"wrong password", repo.URL, "with-wrong-password", codes.Unauthenticated, "the server did not accept the credential", "Authentication failed", false},
		{"repository the server does not have", strings.TrimSuffix(repo.URL, ".git") + "-absent.git", accountReader, codes.NotFound, "the server has no repository at the URL", "not found", false},
		{"commit the repository does not have", repo.URL, accountReader, codes.NotFound, "the repository does not have the commit", "not our ref", false},
		{"server that cannot be reached", nothingListens, accountReader, codes.Unavailable, "the server could not be reached", "Failed to connect", true},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			volumeID, target := fmt.Sprintf("server-error-%d", i), targetPath(t)
			req := publishRequest(volumeID, target, ns, map[string]string{settings.Repository: tt.url, settings.Commit: strings.Repeat("cd", 20)})
			req.VolumeContext[ctxSAName] = tt.account
			before := len(logged.String())
			_, err := node.NodePublishVolume(testCtx(t), req)
			if status.Code(err) != tt.code || !strings.Contains(err.Error(), tt.message) {
				t.Fatalf("want %s with %q, got %v", tt.code, tt.message, err)
			}
			for _, private := range []string{server.Password, "not-the-password", "127.0.0.1", "://"} {
				if strings.Contains(err.Error(), private) {
					t.Fatalf("the message contains %q: %v", private, err)
				}
			}
			// The log has the cause in git's own words, and the volume.
			if entry := logged.String()[before:]; !strings.Contains(entry, tt.logged) || !strings.Contains(entry, volumeID) {
				t.Fatalf("the log lacks %q or the volume: %s", tt.logged, entry)
			}
			if strings.Contains(logged.String(), server.Password) {
				t.Fatal("the log contains the password")
			}
			if s.referenced(t, volumeID, target) != tt.stays {
				t.Fatalf("reference present: %v, want %v", !tt.stays, tt.stays)
			}
			// After an answer that leaves the volume in doubt, the kubelet unpublishes it.
			if _, err := node.NodeUnpublishVolume(testCtx(t), unpublishRequest(volumeID, target)); err != nil {
				t.Fatal(err)
			}
			gone(t, s, volumeID, target)
		})
	}
	s.empty(t)
}

// A pod whose volume is on the node already gets no event. A pod whose volume cannot be cloned
// is told that the clone began and why it failed, in the words of the gRPC message. A pod whose
// ServiceAccount links to a Secret that does not exist is told so.
func TestNodePublishVolumeEvents(t *testing.T) {
	s := openStore(t)
	node, _ := startNode(t, s, time.Minute)
	ns := testNamespace(t)
	createAccount(t, ns, "with-missing-secret", "git-server", "absent-secret")

	// Two pods use one PersistentVolume; the second finds its files on the node.
	const shared = "pvc-4c2c2d5c-6f0b-4a43-9d0e-1e2f3a4b5c6d"
	first := forPod(persistent(publishRequest(shared, targetPath(t), ns, smallVolume(t))), "first-pod")
	first.VolumeContext[ctxSAName] = "with-missing-secret"
	if _, err := node.NodePublishVolume(testCtx(t), first); err != nil {
		t.Fatal(err)
	}
	served := forPod(persistent(publishRequest(shared, targetPath(t), ns, smallVolume(t))), "served-pod")
	if _, err := node.NodePublishVolume(testCtx(t), served); err != nil {
		t.Fatal(err)
	}

	attributes := smallVolume(t)
	attributes[settings.Commit] = strings.Repeat("ef", 20)
	failing := forPod(publishRequest("events-failing", targetPath(t), ns, attributes), "failing-pod")
	_, err := node.NodePublishVolume(testCtx(t), failing)
	if status.Code(err) != codes.NotFound {
		t.Fatalf("want NOT_FOUND for a commit the repository does not have, got %v", err)
	}

	found := waitForEvents(t, ns, "failing-pod", "Cloning", "CloneFailed")
	failed := found[1]
	if failed.Type != corev1.EventTypeWarning || !strings.Contains(failed.Note, "the repository does not have the commit") {
		t.Fatalf("CloneFailed event: %s %q", failed.Type, failed.Note)
	}
	found = waitForEvents(t, ns, "first-pod", "Cloning", "SecretNotFound", "Cloned")
	if missing := found[1]; missing.Type != corev1.EventTypeWarning || !strings.Contains(missing.Note, "absent-secret") || !strings.Contains(missing.Note, "with-missing-secret") {
		t.Fatalf("SecretNotFound event: %s %q", missing.Type, missing.Note)
	}
	// The events of the other pods have arrived, so one for this pod would have too.
	if found := podEvents(t, ns, "served-pod"); len(found) != 0 {
		t.Fatalf("a pod whose volume was on the node got events: %+v", found)
	}

	// The next call for the same volume tells the pod again: the wait ended with the failure.
	// An event that is recorded again is not a new object; the first one says that it repeats.
	if _, err := node.NodePublishVolume(testCtx(t), failing); status.Code(err) != codes.NotFound {
		t.Fatalf("second call: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		repeated := 0
		for _, e := range podEvents(t, ns, "failing-pod") {
			if e.Series != nil {
				repeated++
			}
		}
		if repeated == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of the failing pod's two events repeat after a second call, want both", repeated)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// What the kubelet sends for a claim with the access mode ReadOnlyMany is published read-only,
// though the request itself does not say read-only. Keys that Kubernetes adds and the driver
// does not know are passed over.
func TestNodePublishVolumeOfAClaim(t *testing.T) {
	s := openStore(t)
	node, _ := startNode(t, s, time.Minute)
	ns := testNamespace(t)
	for name, mutate := range map[string]func(*csipb.NodePublishVolumeRequest){
		"ReadOnlyMany": func(*csipb.NodePublishVolumeRequest) {},
		"ReadWriteOnce with readOnly on the pod": func(r *csipb.NodePublishVolumeRequest) {
			r.Readonly = true
			r.VolumeCapability.AccessMode.Mode = csipb.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
		},
		"a key of a later Kubernetes": func(r *csipb.NodePublishVolumeRequest) {
			maps.Copy(r.VolumeContext, map[string]string{"csi.storage.k8s.io/serviceAccount.tokens": "{}", "csi.storage.k8s.io/something-new": "x"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			target := targetPath(t)
			req := persistent(publishRequest("pvc-"+digest(name)[:12], target, ns, smallVolume(t)))
			mutate(req)
			if _, err := node.NodePublishVolume(testCtx(t), req); err != nil {
				t.Fatal(err)
			}
			readOnlyMount(t, target)
			if len(listing(t, target)) == 0 {
				t.Fatal("the volume is empty")
			}
		})
	}
}
