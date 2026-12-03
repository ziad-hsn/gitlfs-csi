package csi

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ziad-hsn/gitlfs-csi/internal/mount"
	"github.com/ziad-hsn/gitlfs-csi/internal/mount/mounttest"
	"github.com/ziad-hsn/gitlfs-csi/internal/store"
)

func unpublishRequest(volumeID, target string) *csipb.NodeUnpublishVolumeRequest {
	return &csipb.NodeUnpublishVolumeRequest{VolumeId: volumeID, TargetPath: target}
}

// gone checks that nothing is left of a volume: no mount, no target directory, no reference.
func gone(t *testing.T, root, volumeID, target string) {
	t.Helper()
	if got := mounttest.Count(t, target); got != 0 {
		t.Fatalf("%d mounts left at the target", got)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the target is still there: %v", err)
	}
	if referenced(t, root, volumeID) {
		t.Fatal("the volume still has its reference")
	}
}

func TestNodeUnpublishVolume(t *testing.T) {
	s, root := fetchedStore(t)
	node, _ := startNode(t, s, time.Minute)
	target := targetPath(t)
	commit := smallCommit(t)
	if _, err := node.NodePublishVolume(testCtx(t), publishRequest("unpublish-1", target, testRepository(t, "ml"), commit, "ml")); err != nil {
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
	if got := mounttest.Count(t, target); got != 1 || !referenced(t, root, "unpublish-1") {
		t.Fatalf("after the refused call: %d mounts, want 1 and a reference", got)
	}

	if _, err := node.NodeUnpublishVolume(testCtx(t), req); err != nil {
		t.Fatal(err)
	}
	gone(t, root, "unpublish-1", target)

	// Another volume still uses the tree, so the tree stays.
	tree, err := store.TreeOf(mustEnv(t, "LFSCSI_TEST_GIT_URL"), commit)
	if err != nil {
		t.Fatal(err)
	}
	treeDir, err := s.TreePath(tree)
	if err != nil {
		t.Fatal(err)
	}
	if entries := listing(t, treeDir); len(entries) == 0 {
		t.Fatal("the tree another volume uses is gone")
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
	s, root := fetchedStore(t)
	node, _ := startNode(t, s, time.Minute)
	repo, commit := testRepository(t, "ml"), smallCommit(t)
	tree, err := store.TreeOf(mustEnv(t, "LFSCSI_TEST_GIT_URL"), commit)
	if err != nil {
		t.Fatal(err)
	}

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
		"reference lost": func(t *testing.T, volumeID, _ string) {
			if err := s.RemoveReference(volumeID); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			volumeID, target := "partly-gone", targetPath(t)
			if _, err := node.NodePublishVolume(testCtx(t), publishRequest(volumeID, target, repo, commit, "ml")); err != nil {
				t.Fatal(err)
			}
			prepare(t, volumeID, target)
			if _, err := node.NodeUnpublishVolume(testCtx(t), unpublishRequest(volumeID, target)); err != nil {
				t.Fatal(err)
			}
			gone(t, root, volumeID, target)
		})
	}

	// A publish that answered ABORTED left a reference and nothing else.
	t.Run("never mounted", func(t *testing.T) {
		volumeID, target := "never-mounted", targetPath(t)
		if err := s.AddReference(volumeID, tree); err != nil {
			t.Fatal(err)
		}
		if _, err := node.NodeUnpublishVolume(testCtx(t), unpublishRequest(volumeID, target)); err != nil {
			t.Fatal(err)
		}
		gone(t, root, volumeID, target)
	})
}

func TestNodeUnpublishVolumeRejects(t *testing.T) {
	s, root := fetchedStore(t)
	node, service := startNode(t, s, time.Minute)
	target := targetPath(t)
	if _, err := node.NodePublishVolume(testCtx(t), publishRequest("unpublish-rejected", target, testRepository(t, "ml"), smallCommit(t), "ml")); err != nil {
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

	// Two calls for one volume do not run at the same time.
	release, ok := service.claim("unpublish-rejected")
	if !ok {
		t.Fatal("the volume is taken while no call runs")
	}
	_, err := node.NodeUnpublishVolume(testCtx(t), unpublishRequest("unpublish-rejected", target))
	release()
	if status.Code(err) != codes.Aborted {
		t.Fatalf("want ABORTED for a busy volume, got %v", err)
	}

	// None of the refused calls touched the volume.
	if got := mounttest.Count(t, target); got != 1 || !referenced(t, root, "unpublish-rejected") {
		t.Fatalf("after the refused calls: %d mounts, want 1 and a reference", got)
	}
}
