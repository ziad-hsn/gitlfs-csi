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

// NodeUnpublishVolume takes a volume away from its target path and drops its reference in the
// store. Every step can be repeated, so a call for a volume that is partly gone, gone, or was
// never published answers OK.
func (n *Node) NodeUnpublishVolume(_ context.Context, req *csipb.NodeUnpublishVolumeRequest) (*csipb.NodeUnpublishVolumeResponse, error) {
	volumeID, target := req.GetVolumeId(), req.GetTargetPath()
	if err := checkVolume(volumeID, target); err != nil {
		return nil, err
	}
	release, ok := n.claim(volumeID)
	if !ok {
		return nil, status.Errorf(codes.Aborted, "another call for volume %s is running", volumeID)
	}
	defer release()

	if err := mount.Unmount(target); err != nil {
		if errors.Is(err, unix.EBUSY) {
			// The volume is still in use, so it keeps its reference.
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
		return nil, status.Error(codes.Internal, err.Error())
	}
	if err := n.store.RemoveReference(volumeID); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, status.Error(codes.Internal, err.Error())
	}
	n.collect()
	return &csipb.NodeUnpublishVolumeResponse{}, nil
}
