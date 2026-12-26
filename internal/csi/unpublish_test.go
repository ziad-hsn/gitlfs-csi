package csi

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ziad-hsn/gitlfs-csi/internal/git/gittest"
	"github.com/ziad-hsn/gitlfs-csi/internal/mount"
	"github.com/ziad-hsn/gitlfs-csi/internal/mount/mounttest"
	"github.com/ziad-hsn/gitlfs-csi/internal/settings"
)

func unpublishRequest(volumeID, target string) *csipb.NodeUnpublishVolumeRequest {
	return &csipb.NodeUnpublishVolumeRequest{VolumeId: volumeID, TargetPath: target}
}

// gone checks that nothing is left of a volume at a target path: no mount, no target
// directory, no reference.
func gone(t *testing.T, s *testStore, volumeID, target string) {
	t.Helper()
	if got := mounttest.Count(t, target); got != 0 {
		t.Fatalf("%d mounts left at the target", got)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the target is still there: %v", err)
	}
	if s.referenced(t, volumeID, target) {
		t.Fatal("the volume still has its reference")
	}
}

func TestNodeUnpublishVolume(t *testing.T) {
	s := openStore(t)
	node, _ := startNode(t, s, time.Minute)
	ns := testNamespace(t)
	target := targetPath(t)
	if _, err := node.NodePublishVolume(testCtx(t), publishRequest("unpublish-1", target, ns, smallVolume(t))); err != nil {
		t.Fatal(err)
	}
	other := targetPath(t)
	if _, err := node.NodePublishVolume(testCtx(t), publishRequest("unpublish-other", other, ns, smallVolume(t))); err != nil {
		t.Fatal(err)
	}
	req := unpublishRequest("unpublish-1", target)

	// A volume that is in use stays as it is.
	held, err := os.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	_, err = node.NodeUnpublishVolume(testCtx(t), req)
	if closeErr := held.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("want FAILED_PRECONDITION for a volume in use, got %v", err)
	}
	if got := mounttest.Count(t, target); got != 1 || !s.referenced(t, "unpublish-1", target) {
		t.Fatalf("after the refused call: %d mounts, want 1 and a reference", got)
	}

	if _, err := node.NodeUnpublishVolume(testCtx(t), req); err != nil {
		t.Fatal(err)
	}
	gone(t, s, "unpublish-1", target)
	if _, cloned := s.Tree("unpublish-1"); cloned {
		t.Fatal("the files of the volume stayed after its only reference")
	}
	// The other volume is untouched.
	if _, cloned := s.Tree("unpublish-other"); !cloned || len(listing(t, other)) == 0 {
		t.Fatal("another volume lost its files")
	}

	// The kubelet repeats a call whose answer it did not get.
	if _, err := node.NodeUnpublishVolume(testCtx(t), req); err != nil {
		t.Fatalf("repeated call: %v", err)
	}
	// A volume the driver has never seen.
	if _, err := node.NodeUnpublishVolume(testCtx(t), unpublishRequest("never-published", filepath.Join(t.TempDir(), "mount"))); err != nil {
		t.Fatalf("unknown volume: %v", err)
	}
}

// What a volume has left differs with how far its publish got and what happened to the node
// since. Each state unpublishes to nothing.
func TestNodeUnpublishVolumePartlyGone(t *testing.T) {
	s := openStore(t)
	node, _ := startNode(t, s, time.Minute)
	ns := testNamespace(t)

	for name, prepare := range map[string]func(t *testing.T, volumeID, target string){
		// The node restarted: mounts do not survive that, directories and references do.
		"mount lost": func(t *testing.T, _, target string) {
			if err := mount.Unmount(target); err != nil {
				t.Fatal(err)
			}
		},
		"mount and target lost": func(t *testing.T, _, target string) {
			if err := errors.Join(mount.Unmount(target), os.Remove(target)); err != nil {
				t.Fatal(err)
			}
		},
		// An earlier unpublish got as far as dropping the reference.
		"reference lost": func(t *testing.T, volumeID, target string) {
			if err := s.RemoveReference(volumeID, target); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			volumeID, target := "partly-gone", targetPath(t)
			if _, err := node.NodePublishVolume(testCtx(t), publishRequest(volumeID, target, ns, smallVolume(t))); err != nil {
				t.Fatal(err)
			}
			prepare(t, volumeID, target)
			if _, err := node.NodeUnpublishVolume(testCtx(t), unpublishRequest(volumeID, target)); err != nil {
				t.Fatal(err)
			}
			gone(t, s, volumeID, target)
			s.empty(t)
		})
	}

	// A publish that answered ABORTED left a reference and nothing else.
	t.Run("never mounted", func(t *testing.T) {
		volumeID, target := "never-mounted", targetPath(t)
		if err := s.AddReference(volumeID, target); err != nil {
			t.Fatal(err)
		}
		if _, err := node.NodeUnpublishVolume(testCtx(t), unpublishRequest(volumeID, target)); err != nil {
			t.Fatal(err)
		}
		gone(t, s, volumeID, target)
		s.empty(t)
	})
}

// A volume that is unpublished while it is being cloned does not go on being cloned.
func TestNodeUnpublishVolumeStopsTheClone(t *testing.T) {
	s := openStore(t)
	node, _ := startNode(t, s, 500*time.Millisecond)
	ns := testNamespace(t)
	target := targetPath(t)
	// A server that takes the connection and never answers.
	attributes := map[string]string{settings.Repository: gittest.SilentServer(t), settings.Commit: strings.Repeat("ab", 20)}
	_, err := node.NodePublishVolume(testCtx(t), publishRequest("stopped-1", target, ns, attributes))
	if status.Code(err) != codes.Aborted {
		t.Fatalf("want ABORTED while the clone waits for the server, got %v", err)
	}
	if got := s.clones.done.Load(); got != 0 {
		t.Fatalf("%d clones ended before the unpublish", got)
	}
	if _, err := node.NodeUnpublishVolume(testCtx(t), unpublishRequest("stopped-1", target)); err != nil {
		t.Fatal(err)
	}
	gone(t, s, "stopped-1", target)
	deadline := time.Now().Add(30 * time.Second)
	for s.clones.failed.Load() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the clone went on after its volume was unpublished")
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.empty(t)
}

func TestNodeUnpublishVolumeRejects(t *testing.T) {
	s := openStore(t)
	node, service := startNode(t, s, time.Minute)
	target := targetPath(t)
	if _, err := node.NodePublishVolume(testCtx(t), publishRequest("unpublish-rejected", target, testNamespace(t), smallVolume(t))); err != nil {
		t.Fatal(err)
	}

	for name, req := range map[string]*csipb.NodeUnpublishVolumeRequest{
		"no volume id":         unpublishRequest("", target),
		"no target path":       unpublishRequest("unpublish-rejected", ""),
		"relative target path": unpublishRequest("unpublish-rejected", "pods/mount"),
	} {
		if _, err := node.NodeUnpublishVolume(testCtx(t), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: want INVALID_ARGUMENT, got %v", name, err)
		}
	}

	// Two calls for one volume at one target path do not run at the same time.
	release, ok := service.claim("unpublish-rejected", target)
	if !ok {
		t.Fatal("the volume is taken while no call runs")
	}
	_, err := node.NodeUnpublishVolume(testCtx(t), unpublishRequest("unpublish-rejected", target))
	release()
	if status.Code(err) != codes.Aborted {
		t.Fatalf("want ABORTED for a busy volume, got %v", err)
	}

	// None of the refused calls touched the volume.
	if got := mounttest.Count(t, target); got != 1 || !s.referenced(t, "unpublish-rejected", target) {
		t.Fatalf("after the refused calls: %d mounts, want 1 and a reference", got)
	}
}
