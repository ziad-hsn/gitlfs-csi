package csi

import (
	"context"
	"errors"
	"io/fs"
	"os"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ziad-hsn/gitlfs-csi/internal/mount"
)

// NodeUnpublishVolume takes a volume away from its target path and drops the reference of that
// path; with the volume's last reference its files go, and a clone of it that is running stops.
// Every step can be repeated, so a call for a volume that is partly gone, gone, or was never
// published answers OK.
func (n *Node) NodeUnpublishVolume(_ context.Context, req *csipb.NodeUnpublishVolumeRequest) (*csipb.NodeUnpublishVolumeResponse, error) {
	volumeID, target := req.GetVolumeId(), req.GetTargetPath()
	if err := checkVolume(volumeID, target); err != nil {
		return nil, err
	}
	release, ok := n.claim(volumeID, target)
	if !ok {
		return nil, status.Errorf(codes.Aborted, "another call for volume %s at this target path is running", volumeID)
	}
	defer release()

	if err := n.unpublish(volumeID, target); err != nil {
		// Everything in the error happened on the node, so its text can go to the caller.
		code := codes.Internal
		if errors.Is(err, unix.EBUSY) {
			code = codes.FailedPrecondition
		}
		n.log.Warn("unpublishing a volume failed", "volume", volumeID, "code", code.String(), "error", err)
		return nil, status.Error(code, err.Error())
	}
	// A volume that is unpublished while it is still being cloned waits no longer.
	n.stopWaiting(place(volumeID, target))
	return &csipb.NodeUnpublishVolumeResponse{}, nil
}

// unpublish removes the mount, the reference and the target directory of a volume. A mount that
// is in use stops it before the reference: the volume still shows its files.
func (n *Node) unpublish(volumeID, target string) error {
	if err := mount.Unmount(target); err != nil {
		return err
	}
	if err := n.volumes.RemoveReference(volumeID, target); err != nil {
		return err
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
