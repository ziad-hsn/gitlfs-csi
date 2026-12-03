package csi

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ziad-hsn/gitlfs-csi/internal/repository"
)

func TestNewNode(t *testing.T) {
	s, _ := openStore(t)
	// The constructor only keeps the reader.
	reader := repository.NewReader(nil, "driver")
	valid := func() NodeOptions {
		return NodeOptions{NodeID: "node-1", Store: s, Repositories: reader, PublishWait: time.Minute, Log: slog.New(slog.DiscardHandler), Events: noEvents{t}}
	}
	for _, id := range []string{"node-1", "n", strings.Repeat("n", 256)} {
		o := valid()
		o.NodeID = id
		if _, err := NewNode(o); err != nil {
			t.Errorf("%d-byte id: %v", len(id), err)
		}
	}
	for name, mutate := range map[string]func(*NodeOptions){
		"empty node id":     func(o *NodeOptions) { o.NodeID = "" },
		"node id too long":  func(o *NodeOptions) { o.NodeID = strings.Repeat("n", 257) },
		"no store":          func(o *NodeOptions) { o.Store = nil },
		"no reader":         func(o *NodeOptions) { o.Repositories = nil },
		"no publish wait":   func(o *NodeOptions) { o.PublishWait = 0 },
		"negative wait":     func(o *NodeOptions) { o.PublishWait = -time.Second },
		"no logger":         func(o *NodeOptions) { o.Log = nil },
		"no event recorder": func(o *NodeOptions) { o.Events = nil },
	} {
		o := valid()
		mutate(&o)
		if _, err := NewNode(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestNodeInformation(t *testing.T) {
	s, _ := openStore(t)
	node, err := NewNode(NodeOptions{NodeID: "node-1", Store: s, Repositories: repository.NewReader(nil, "driver"), PublishWait: time.Minute, Log: slog.New(slog.DiscardHandler), Events: noEvents{t}})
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
