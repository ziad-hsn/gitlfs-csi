package csi

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"

	"github.com/ziad-hsn/gitlfs-csi/internal/credentials"
	"github.com/ziad-hsn/gitlfs-csi/internal/failure"
	"github.com/ziad-hsn/gitlfs-csi/internal/mount"
	"github.com/ziad-hsn/gitlfs-csi/internal/volumes"
)

const (
	// maxNodeIDLength is the CSI limit for a node id.
	maxNodeIDLength = 256
	// replyMargin is how long before its caller's deadline NodePublishVolume stops waiting for a
	// clone, so that its answer arrives in time.
	replyMargin = 5 * time.Second
)

// NodeOptions configures the Node service.
type NodeOptions struct {
	// NodeID identifies the node to the kubelet.
	NodeID string
	// Volumes holds the files that volumes show.
	Volumes *volumes.Store
	// Credentials finds what a pod's ServiceAccount may use to sign in to Git and LFS servers.
	Credentials *credentials.Reader
	// PublishWait is how long NodePublishVolume waits for a clone before it answers ABORTED and
	// leaves it to the kubelet to call again. It must be shorter than the two minutes the kubelet
	// gives a call.
	PublishWait time.Duration
	// Log receives the calls that fail, with the whole error.
	Log *slog.Logger
	// Events records on a pod that its volume is being cloned, has been cloned, or could not be
	// cloned.
	Events events.EventRecorder
}

// Node is the CSI Node service. The calls it does not define answer UNIMPLEMENTED: the driver
// has no staging step, no volume statistics and no expansion.
type Node struct {
	csipb.UnimplementedNodeServer
	nodeID      string
	volumes     *volumes.Store
	credentials *credentials.Reader
	publishWait time.Duration
	log         *slog.Logger
	events      events.EventRecorder

	mu sync.Mutex
	// busy holds the places a call is working on; see place.
	busy map[string]struct{}
	// waiting holds the places whose pod was told that its volume is being cloned, and when.
	waiting map[string]time.Time
}

// place names one volume at one target path. A volume that several pods of a node use is
// published once for each, and those calls do not wait for one another.
func place(volumeID, target string) string { return volumeID + "\x00" + target }

// NewNode returns the Node service.
func NewNode(o NodeOptions) (*Node, error) {
	switch {
	case o.NodeID == "" || len(o.NodeID) > maxNodeIDLength:
		return nil, fmt.Errorf("node id must have 1 to %d bytes, got %d", maxNodeIDLength, len(o.NodeID))
	case o.Volumes == nil:
		return nil, errors.New("the node service needs a store of volumes")
	case o.Credentials == nil:
		return nil, errors.New("the node service needs a reader of credentials")
	case o.PublishWait <= 0:
		return nil, fmt.Errorf("publish wait must be positive, got %s", o.PublishWait)
	case o.Log == nil:
		return nil, errors.New("the node service needs a logger")
	case o.Events == nil:
		return nil, errors.New("the node service needs an event recorder")
	}
	return &Node{
		nodeID:      o.NodeID,
		volumes:     o.Volumes,
		credentials: o.Credentials,
		publishWait: o.PublishWait,
		log:         o.Log,
		events:      o.Events,
		busy:        map[string]struct{}{},
		waiting:     map[string]time.Time{},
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

// NodePublishVolume mounts the files of a volume read-only at the target path.
//
// The files are cloned on the first call for the volume. A clone can take longer than the
// kubelet waits, so the call answers ABORTED after the publish wait and the clone goes on; the
// kubelet calls again and the call joins it. A call for a volume that is already published at
// the target answers OK.
func (n *Node) NodePublishVolume(ctx context.Context, req *csipb.NodePublishVolumeRequest) (*csipb.NodePublishVolumeResponse, error) {
	volumeID, target := req.GetVolumeId(), req.GetTargetPath()
	if err := checkVolume(volumeID, target); err != nil {
		return nil, err
	}
	if err := checkCapability(req.GetVolumeCapability()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if !readOnly(req) {
		return nil, status.Error(codes.InvalidArgument, "the volume cannot be written to: the pod has to say readOnly: true for it, or its claim has to have the access mode ReadOnlyMany")
	}
	attrs, err := parseVolumeAttributes(req.GetVolumeContext())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	release, ok := n.claim(volumeID, target)
	if !ok {
		return nil, status.Errorf(codes.Aborted, "another call for volume %s at this target path is running", volumeID)
	}
	defer release()

	err = n.publish(ctx, volumeID, target, attrs)
	if err == nil {
		return &csipb.NodePublishVolumeResponse{}, nil
	}
	code, message := failure.Describe(err)
	log := n.log.With("volume", volumeID, "repository", attrs.Repository, "shows", attrs.What(),
		"namespace", attrs.PodNamespace, "pod", attrs.PodName)
	if code == codes.Aborted {
		log.Info("a volume waits for its clone")
	} else {
		log.Warn("publishing a volume failed", "code", code.String(), "error", err)
	}
	return nil, status.Error(code, message)
}

// readOnly reports whether a publish call is for a volume that nothing writes to: the pod says
// so, or the access mode of its claim does.
func readOnly(req *csipb.NodePublishVolumeRequest) bool {
	if req.GetReadonly() {
		return true
	}
	switch req.GetVolumeCapability().GetAccessMode().GetMode() {
	case csipb.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY, csipb.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY:
		return true
	}
	return false
}

// publish waits for the files of a volume and mounts them.
func (n *Node) publish(ctx context.Context, volumeID, target string, attrs volumeAttributes) error {
	// The reference comes before the clone: it keeps what the clone has written while the
	// kubelet is between two calls.
	if err := n.volumes.AddReference(volumeID, target); err != nil {
		return err
	}
	path, err := n.waitForTree(ctx, volumeID, target, attrs)
	if err == nil {
		err = mountAt(path, target)
	}
	if err != nil {
		if code, _ := failure.Describe(err); !volumeStays(code) {
			// The kubelet will not call NodeUnpublishVolume for this volume.
			n.forget(volumeID, target)
		}
		return err
	}
	return nil
}

// waitForTree returns the directory with a volume's files once they are all there. A pod that
// has to wait for a clone gets an event when the wait begins and one when it ends.
func (n *Node) waitForTree(ctx context.Context, volumeID, target string, attrs volumeAttributes) (string, error) {
	at := place(volumeID, target)
	path, there := n.volumes.Tree(volumeID)
	var err error
	if !there {
		path, err = n.clone(ctx, volumeID, at, attrs)
	}
	code, message := codes.OK, ""
	if err != nil {
		code, message = failure.Describe(err)
	}
	if volumeStays(code) {
		// The clone goes on, or can be tried again, and the kubelet calls again.
		return "", err
	}
	if since, waited := n.stopWaiting(at); waited {
		if err != nil {
			n.event(attrs, corev1.EventTypeWarning, "CloneFailed", "Cloning %s of %s failed: %s", attrs.What(), attrs.Repository, message)
		} else {
			n.event(attrs, corev1.EventTypeNormal, "Cloned", "Cloned %s of %s in %s", attrs.What(), attrs.Repository, time.Since(since).Round(time.Second))
		}
	}
	return path, err
}

// clone reads the credentials of the pod's ServiceAccount and waits, for the publish wait at
// most, for the clone of the volume: the one it starts or the one that is running.
func (n *Node) clone(ctx context.Context, volumeID, at string, attrs volumeAttributes) (string, error) {
	found, err := n.credentials.ForServiceAccount(ctx, attrs.PodNamespace, attrs.ServiceAccount)
	if err != nil {
		return "", err
	}
	if n.startWaiting(at) {
		n.event(attrs, corev1.EventTypeNormal, "Cloning", "Cloning %s of %s", attrs.What(), attrs.Repository)
		if len(found.Missing) > 0 {
			n.event(attrs, corev1.EventTypeWarning, "SecretNotFound", "ServiceAccount %s links to Secrets that do not exist: %s", attrs.ServiceAccount, strings.Join(found.Missing, ", "))
		}
	}
	wait := n.publishWait
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline)-replyMargin)
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	return n.volumes.Ensure(waitCtx, volumeID, volumes.Source{
		URL: attrs.Repository, Commit: attrs.Commit, Branch: attrs.Branch, Tag: attrs.Tag,
		LFSURL: attrs.LFSURL, Credentials: found.Credentials, NoProgress: attrs.NoProgress,
	})
}

// event records an event on the pod of a volume. The kubelet names the pod only when the
// CSIDriver object asks for it; without the name there is nothing to attach an event to.
func (n *Node) event(attrs volumeAttributes, eventType, reason, format string, args ...any) {
	if attrs.PodName == "" || attrs.PodUID == "" {
		return
	}
	pod := &corev1.ObjectReference{APIVersion: "v1", Kind: "Pod", Namespace: attrs.PodNamespace, Name: attrs.PodName, UID: types.UID(attrs.PodUID)}
	n.events.Eventf(pod, nil, eventType, reason, "Clone", format, args...)
}

// startWaiting notes that a place waits for a clone. It is false if that was noted before.
func (n *Node) startWaiting(at string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, waiting := n.waiting[at]; waiting {
		return false
	}
	n.waiting[at] = time.Now()
	return true
}

// stopWaiting ends the wait of a place and returns when it began, if the place was waiting.
func (n *Node) stopWaiting(at string) (since time.Time, waited bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	since, waited = n.waiting[at]
	delete(n.waiting, at)
	return since, waited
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

// mountAt mounts the files in path at target, which it creates. The kubelet makes the parent
// directory and leaves the target to the driver.
func mountAt(path, target string) error {
	if err := os.Mkdir(target, 0o750); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return mount.BindReadOnly(path, target)
}

// claim marks a volume at a target path as being worked on. It fails while another call works
// on the same.
func (n *Node) claim(volumeID, target string) (release func(), ok bool) {
	at := place(volumeID, target)
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, taken := n.busy[at]; taken {
		return nil, false
	}
	n.busy[at] = struct{}{}
	return func() {
		n.mu.Lock()
		delete(n.busy, at)
		n.mu.Unlock()
	}, true
}

// forget drops the reference of a volume at a target path; with the volume's last reference
// its files go. A failure does not change the answer of the call: the reference is dropped
// again by the next call for the volume.
func (n *Node) forget(volumeID, target string) {
	if err := n.volumes.RemoveReference(volumeID, target); err != nil {
		n.log.Error("removing the reference of a volume failed", "volume", volumeID, "error", err)
	}
}
