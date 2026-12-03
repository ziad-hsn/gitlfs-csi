package csi

import (
	"context"
	"fmt"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
)

// maxNodeIDLength is the CSI limit for a node id.
const maxNodeIDLength = 256

// Node is the CSI Node service. The calls it does not define answer UNIMPLEMENTED: the driver
// has no staging step, no volume statistics and no expansion.
type Node struct {
	csipb.UnimplementedNodeServer
	nodeID string
}

// NewNode returns the Node service of the node with the given id.
func NewNode(nodeID string) (*Node, error) {
	if nodeID == "" || len(nodeID) > maxNodeIDLength {
		return nil, fmt.Errorf("node id must have 1 to %d bytes, got %d", maxNodeIDLength, len(nodeID))
	}
	return &Node{nodeID: nodeID}, nil
}

// NodeGetCapabilities returns no capabilities.
func (n *Node) NodeGetCapabilities(context.Context, *csipb.NodeGetCapabilitiesRequest) (*csipb.NodeGetCapabilitiesResponse, error) {
	return &csipb.NodeGetCapabilitiesResponse{}, nil
}

// NodeGetInfo returns the node's id. Volumes have no topology and no limit per node.
func (n *Node) NodeGetInfo(context.Context, *csipb.NodeGetInfoRequest) (*csipb.NodeGetInfoResponse, error) {
	return &csipb.NodeGetInfoResponse{NodeId: n.nodeID}, nil
}
