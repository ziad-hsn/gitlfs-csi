package csi

import (
	"strings"
	"testing"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestNewNode(t *testing.T) {
	for _, id := range []string{"node-1", "n", strings.Repeat("n", 256)} {
		if _, err := NewNode(id); err != nil {
			t.Errorf("%d-byte id: %v", len(id), err)
		}
	}
	for _, id := range []string{"", strings.Repeat("n", 257)} {
		if _, err := NewNode(id); err == nil {
			t.Errorf("%d-byte id accepted", len(id))
		}
	}
}

func TestNodeInformation(t *testing.T) {
	node, err := NewNode("node-1")
	if err != nil {
		t.Fatal(err)
	}
	conn := serve(t, func(server *grpc.Server) { csipb.RegisterNodeServer(server, node) })
	client := csipb.NewNodeClient(conn)

	capabilities, err := client.NodeGetCapabilities(testCtx(t), &csipb.NodeGetCapabilitiesRequest{})
	if err != nil || len(capabilities.GetCapabilities()) != 0 {
		t.Fatalf("NodeGetCapabilities: %v, %v", capabilities, err)
	}
	info, err := client.NodeGetInfo(testCtx(t), &csipb.NodeGetInfoRequest{})
	if err != nil || info.GetNodeId() != "node-1" || info.GetMaxVolumesPerNode() != 0 || info.GetAccessibleTopology() != nil {
		t.Fatalf("NodeGetInfo: %v, %v", info, err)
	}

	// What the driver does not offer answers UNIMPLEMENTED: the other node calls, and the
	// controller service as a whole.
	if _, err := client.NodeStageVolume(testCtx(t), &csipb.NodeStageVolumeRequest{}); status.Code(err) != codes.Unimplemented {
		t.Errorf("NodeStageVolume: %v", err)
	}
	if _, err := client.NodeGetVolumeStats(testCtx(t), &csipb.NodeGetVolumeStatsRequest{}); status.Code(err) != codes.Unimplemented {
		t.Errorf("NodeGetVolumeStats: %v", err)
	}
	controller := csipb.NewControllerClient(conn)
	if _, err := controller.ControllerGetCapabilities(testCtx(t), &csipb.ControllerGetCapabilitiesRequest{}); status.Code(err) != codes.Unimplemented {
		t.Errorf("ControllerGetCapabilities: %v", err)
	}
}
