package csi

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/ziad-hsn/gitlfs-csi/internal/store"
)

// serve runs a gRPC server with the registered services on a Unix socket and returns a
// connection to it.
func serve(t *testing.T, register func(*grpc.Server)) *grpc.ClientConn {
	t.Helper()
	// A socket path is limited to about a hundred bytes, so it gets a short directory.
	dir, err := os.MkdirTemp("", "csi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	register(server)
	go func() {
		if err := server.Serve(listener); err != nil {
			t.Errorf("gRPC server: %v", err)
		}
	}()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func openStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "store")
	s, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, root
}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func TestNewIdentity(t *testing.T) {
	s, _ := openStore(t)
	for _, name := range []string{"gitlfs-csi", "gitlfs.csi.example.org", "a", "A1", strings.Repeat("a", 63)} {
		if _, err := NewIdentity(name, "1.0.0", s); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
	for _, name := range []string{"", "-gitlfs", "gitlfs-", ".gitlfs", "gitlfs csi", "gitlfs_csi", "gitlfs/csi", strings.Repeat("a", 64)} {
		if _, err := NewIdentity(name, "1.0.0", s); err == nil {
			t.Errorf("%q accepted", name)
		}
	}
	if _, err := NewIdentity("gitlfs-csi", "", s); err == nil {
		t.Error("empty version accepted")
	}
}

func TestIdentity(t *testing.T) {
	s, root := openStore(t)
	identity, err := NewIdentity("gitlfs-csi", "1.2.3", s)
	if err != nil {
		t.Fatal(err)
	}
	client := csipb.NewIdentityClient(serve(t, func(server *grpc.Server) { csipb.RegisterIdentityServer(server, identity) }))

	info, err := client.GetPluginInfo(testCtx(t), &csipb.GetPluginInfoRequest{})
	if err != nil || info.GetName() != "gitlfs-csi" || info.GetVendorVersion() != "1.2.3" {
		t.Fatalf("GetPluginInfo: %v, %v", info, err)
	}
	capabilities, err := client.GetPluginCapabilities(testCtx(t), &csipb.GetPluginCapabilitiesRequest{})
	if err != nil || len(capabilities.GetCapabilities()) != 0 {
		t.Fatalf("GetPluginCapabilities: %v, %v", capabilities, err)
	}
	probe, err := client.Probe(testCtx(t), &csipb.ProbeRequest{})
	if err != nil || !probe.GetReady().GetValue() {
		t.Fatalf("Probe: %v, %v", probe, err)
	}

	if os.Geteuid() == 0 {
		t.Skip("root writes to read-only directories")
	}
	tmp := filepath.Join(root, "tmp", "objects")
	if err := os.Chmod(tmp, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Without this the test's own cleanup cannot remove the directory.
		if err := os.Chmod(tmp, 0o700); err != nil {
			t.Error(err)
		}
	})
	_, err = client.Probe(testCtx(t), &csipb.ProbeRequest{})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "not writable") {
		t.Fatalf("Probe with a store that cannot be written: %v", err)
	}
}
