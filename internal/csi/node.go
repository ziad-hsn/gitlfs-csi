package csi

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ziad-hsn/gitlfs-csi/internal/mount"
	"github.com/ziad-hsn/gitlfs-csi/internal/repository"
	"github.com/ziad-hsn/gitlfs-csi/internal/store"
)

const (
	// maxNodeIDLength is the CSI limit for a node id.
	maxNodeIDLength = 256
	// replyMargin is how long before its caller's deadline NodePublishVolume stops waiting for a
	// fetch, so that its answer arrives in time.
	replyMargin = 5 * time.Second
)

// NodeOptions configures the Node service.
type NodeOptions struct {
	// NodeID identifies the node to the kubelet.
	NodeID string
	// Store holds the trees that volumes show.
	Store *store.Store
	// Repositories finds the LFSRepository a volume names.
	Repositories *repository.Reader
	// PublishWait is how long NodePublishVolume waits for a fetch before it answers ABORTED and
	// leaves it to the kubelet to call again. It must be shorter than the two minutes the kubelet
	// gives a call.
	PublishWait time.Duration
	// Log receives the calls that fail, with the whole error.
	Log *slog.Logger
}

// Node is the CSI Node service. The calls it does not define answer UNIMPLEMENTED: the driver
// has no staging step, no volume statistics and no expansion.
type Node struct {
	csipb.UnimplementedNodeServer
	nodeID       string
	store        *store.Store
	repositories *repository.Reader
	publishWait  time.Duration
	log          *slog.Logger

	mu sync.Mutex
	// busy holds the volumes a call is working on.
	busy map[string]struct{}
}

// NewNode returns the Node service.
func NewNode(o NodeOptions) (*Node, error) {
	switch {
	case o.NodeID == "" || len(o.NodeID) > maxNodeIDLength:
		return nil, fmt.Errorf("node id must have 1 to %d bytes, got %d", maxNodeIDLength, len(o.NodeID))
	case o.Store == nil:
		return nil, errors.New("the node service needs a store")
	case o.Repositories == nil:
		return nil, errors.New("the node service needs a repository reader")
	case o.PublishWait <= 0:
		return nil, fmt.Errorf("publish wait must be positive, got %s", o.PublishWait)
	case o.Log == nil:
		return nil, errors.New("the node service needs a logger")
	}
	return &Node{
		nodeID:       o.NodeID,
		store:        o.Store,
		repositories: o.Repositories,
		publishWait:  o.PublishWait,
		log:          o.Log,
		busy:         map[string]struct{}{},
	}, nil
}

// NodeGetCapabilities returns no capabilities.
func (n *Node) NodeGetCapabilities(context.Context, *csipb.NodeGetCapabilitiesRequest) (*csipb.NodeGetCapabilitiesResponse, error) {
	return &csipb.NodeGetCapabilitiesResponse{}, nil
}

// NodeGetInfo returns the node's id. Volumes have no topology and no limit per node.
func (n *Node) NodeGetInfo(context.Context, *csipb.NodeGetInfoRequest) (*csipb.NodeGetInfoResponse, error) {
	return &csipb.NodeGetInfoResponse{NodeId: n.nodeID}, nil
}

// NodePublishVolume mounts the tree of a commit read-only at the target path.
//
// The tree is fetched on the first call for it. A fetch can take longer than the kubelet waits,
// so the call answers ABORTED after the publish wait and the fetch goes on; the kubelet calls
// again and the call joins it. A call for a volume that is already published answers OK.
func (n *Node) NodePublishVolume(ctx context.Context, req *csipb.NodePublishVolumeRequest) (*csipb.NodePublishVolumeResponse, error) {
	volumeID, target := req.GetVolumeId(), req.GetTargetPath()
	if err := checkVolume(volumeID, target); err != nil {
		return nil, err
	}
	if err := checkCapability(req.GetVolumeCapability()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	attrs, err := ParseVolumeAttributes(req.GetVolumeContext(), req.GetReadonly())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	release, ok := n.claim(volumeID)
	if !ok {
		return nil, status.Errorf(codes.Aborted, "another call for volume %s is running", volumeID)
	}
	defer release()

	err = n.publish(ctx, volumeID, target, attrs)
	if err == nil {
		return &csipb.NodePublishVolumeResponse{}, nil
	}
	code, message := describe(err)
	log := n.log.With("volume", volumeID, "repository", attrs.Repository, "revision", attrs.Revision,
		"namespace", attrs.PodNamespace, "pod", attrs.PodName)
	if code == codes.Aborted {
		log.Info("a volume waits for its commit")
	} else {
		log.Warn("publishing a volume failed", "code", code.String(), "error", err)
	}
	return nil, status.Error(code, message)
}

// publish finds the repository of a volume, waits for the tree of its commit and mounts it.
func (n *Node) publish(ctx context.Context, volumeID, target string, attrs VolumeAttributes) error {
	repo, err := n.repositories.Get(ctx, attrs.Repository)
	if err != nil {
		return err
	}
	if !repo.Spec.AllowsNamespace(attrs.PodNamespace) {
		return status.Errorf(codes.PermissionDenied, "LFSRepository %q does not allow pods in namespace %q", attrs.Repository, attrs.PodNamespace)
	}
	source := store.Repository{
		GitURL:         repo.Spec.Git.URL,
		GitCredentials: repo.GitCredentials,
		LFSCredentials: repo.LFSCredentials,
	}
	if repo.Spec.LFS != nil {
		source.LFSURL = repo.Spec.LFS.URL
	}
	tree, err := store.TreeOf(source.GitURL, attrs.Revision)
	if err != nil {
		return err
	}

	// The reference comes before the fetch: it keeps what the fetch has downloaded while the
	// kubelet is between two calls.
	if err := n.store.AddReference(volumeID, tree); err != nil {
		return err
	}
	if err := n.mountTree(ctx, source, attrs.Revision, target); err != nil {
		if code, _ := describe(err); !volumeStays(code) {
			// The kubelet will not call NodeUnpublishVolume for this volume.
			n.forget(volumeID)
		}
		return err
	}
	return nil
}

// checkVolume checks the two fields that name a volume in a publish and in an unpublish call.
// The error is a gRPC status.
func checkVolume(volumeID, target string) error {
	if volumeID == "" {
		return status.Error(codes.InvalidArgument, "volume id is required")
	}
	if !filepath.IsAbs(target) {
		return status.Error(codes.InvalidArgument, "target path must be an absolute path")
	}
	return nil
}

// checkCapability accepts what the driver can provide: a mounted directory tree.
func checkCapability(c *csipb.VolumeCapability) error {
	if c == nil {
		return errors.New("volume capability is required")
	}
	m := c.GetMount()
	switch {
	case m == nil:
		return errors.New("only mount volumes are supported, not block volumes")
	case m.GetFsType() != "":
		return fmt.Errorf("fsType %q is not supported: the volume is a directory tree and has no file system of its own", m.GetFsType())
	case len(m.GetMountFlags()) > 0:
		return errors.New("mount options are not supported")
	}
	return nil
}

// mountTree waits for the tree of commit and mounts it at target.
func (n *Node) mountTree(ctx context.Context, source store.Repository, commit, target string) error {
	wait := n.publishWait
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline)-replyMargin)
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	path, err := n.store.Ensure(waitCtx, source, commit)
	if err != nil {
		return err
	}
	// The kubelet makes the parent directory and leaves the target to the driver.
	if err := os.Mkdir(target, 0o750); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return mount.BindReadOnly(path, target)
}

// claim marks a volume as being worked on. It fails while another call works on the volume.
func (n *Node) claim(volumeID string) (release func(), ok bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, taken := n.busy[volumeID]; taken {
		return nil, false
	}
	n.busy[volumeID] = struct{}{}
	return func() {
		n.mu.Lock()
		delete(n.busy, volumeID)
		n.mu.Unlock()
	}, true
}

// forget drops a volume's reference and removes what only that volume kept in the store. A
// failure does not change the answer of the call: the reference is dropped again by the next
// call for the volume.
func (n *Node) forget(volumeID string) {
	if err := n.store.RemoveReference(volumeID); err != nil {
		n.log.Error("removing the reference of a volume failed", "volume", volumeID, "error", err)
		return
	}
	n.collect()
}

// collect removes what no volume uses any more from the store. A failure is logged and does not
// fail the call it happens in: the volume is gone either way, and the store collects again
// after the next unpublish and when it is opened.
func (n *Node) collect() {
	if err := n.store.Collect(); err != nil {
		n.log.Error("collecting the store failed", "error", err)
	}
}
