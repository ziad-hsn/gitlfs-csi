package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/ziad-hsn/gitlfs-csi/internal/git"
	"github.com/ziad-hsn/gitlfs-csi/internal/git/gittest"
	"github.com/ziad-hsn/gitlfs-csi/internal/kubetest"
	"github.com/ziad-hsn/gitlfs-csi/internal/mount/mounttest"
)

// asDriver makes the test binary run as the driver itself: TestDriverRestart starts it that way
// to have a real driver process, with its flags, its signals and its exit.
const asDriver = "LFSCSI_TEST_RUN_AS_DRIVER"

// TestMain gives the tests a mount namespace where the kernel allows one, and stops the API
// server they start. Git starts the test binary as its askpass program, whether the binary runs
// the tests or the driver.
func TestMain(m *testing.M) {
	gittest.Askpass()
	if os.Getenv(asDriver) != "" {
		main()
		return
	}
	mounttest.Enter()
	code := m.Run()
	if err := kubetest.Stop(); err != nil {
		fmt.Fprintln(os.Stderr, "stopping the API server:", err)
		code = 1
	}
	os.Exit(code)
}

func TestParseFlags(t *testing.T) {
	valid := []string{"-endpoint=unix:///csi/csi.sock", "-node-id=node-1", "-store=/var/lib/gitlfs-csi"}
	o, err := parseFlags(valid, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	want := options{
		endpoint: "unix:///csi/csi.sock", nodeID: "node-1", driverName: "gitlfs-csi", storePath: "/var/lib/gitlfs-csi",
		publishWait: 90 * time.Second,
	}
	if o != want || o.socketPath() != "/csi/csi.sock" {
		t.Fatalf("got %+v, want %+v", o, want)
	}
	if user, err := o.user(); user != nil || err != nil {
		t.Fatalf("without -git-user: %+v, %v", user, err)
	}

	all := append(valid[:len(valid):len(valid)], "-driver-name=lfs.csi.example.test", "-kubeconfig=/etc/kubeconfig", "-git-user=65532:65534",
		"-publish-wait=45s", "-metrics-address=:9090")
	o, err = parseFlags(all, io.Discard)
	if err != nil || o.driverName != "lfs.csi.example.test" || o.kubeconfig != "/etc/kubeconfig" || o.publishWait != 45*time.Second || o.metricsAddress != ":9090" {
		t.Fatalf("%+v, %v", o, err)
	}
	if user, err := o.user(); err != nil || user == nil || *user != (git.User{UID: 65532, GID: 65534}) {
		t.Fatalf("-git-user: %+v, %v", user, err)
	}

	// With -provisioner the flags of a node are left out and the lease's namespace is given.
	o, err = parseFlags([]string{"-provisioner", "-leader-election-namespace=gitlfs-csi", "-metrics-address=:9090"}, io.Discard)
	if err != nil || !o.provisioner || o.leaseNamespace != "gitlfs-csi" || o.metricsAddress != ":9090" || o.driverName != "gitlfs-csi" {
		t.Fatalf("-provisioner: %+v, %v", o, err)
	}

	// -version needs nothing else.
	if o, err := parseFlags([]string{"-version"}, io.Discard); err != nil || !o.showVersion {
		t.Fatalf("%+v, %v", o, err)
	}
	var usage bytes.Buffer
	if _, err := parseFlags([]string{"-help"}, &usage); !errors.Is(err, flag.ErrHelp) || !strings.Contains(usage.String(), "-publish-wait") {
		t.Fatalf("-help: %v, usage %q", err, usage.String())
	}

	// replace returns the valid flags with one of them given another value, or left out when
	// the value is "-".
	replace := func(name, value string) []string {
		var args []string
		for _, arg := range valid {
			if !strings.HasPrefix(arg, "-"+name+"=") {
				args = append(args, arg)
			}
		}
		if value == "-" {
			return args
		}
		return append(args, "-"+name+"="+value)
	}
	for _, tt := range []struct {
		name string
		args []string
		flag string
	}{
		{"no endpoint", replace("endpoint", "-"), "-endpoint"},
		{"endpoint over TCP", replace("endpoint", "tcp://127.0.0.1:10000"), "-endpoint"},
		{"endpoint without scheme", replace("endpoint", "/csi/csi.sock"), "-endpoint"},
		{"endpoint with a relative path", replace("endpoint", "unix://csi.sock"), "-endpoint"},
		{"no node id", replace("node-id", "-"), "-node-id"},
		{"empty driver name", append(replace("store", "/s"), "-driver-name="), "-driver-name"},
		{"no store", replace("store", "-"), "-store"},
		{"relative store", replace("store", "var/lib/store"), "-store"},
		{"git user by name", append(replace("store", "/s"), "-git-user=git:git"), "-git-user"},
		{"git user without a group", append(replace("store", "/s"), "-git-user=65532"), "-git-user"},
		{"git user below zero", append(replace("store", "/s"), "-git-user=-1:65532"), "-git-user"},
		{"git user beyond 32 bits", append(replace("store", "/s"), "-git-user=4294967296:1"), "-git-user"},
		{"a flag of the driver's own LFS client", append(replace("store", "/s"), "-lfs-concurrency=4"), "-lfs-concurrency"},
		{"the namespace flag", append(replace("store", "/s"), "-namespace=gitlfs-csi"), "-namespace"},
		{"no publish wait", append(replace("store", "/s"), "-publish-wait=0s"), "-publish-wait"},
		{"publish wait as long as the kubelet's", append(replace("store", "/s"), "-publish-wait=2m"), "-publish-wait"},
		{"publish wait not a duration", append(replace("store", "/s"), "-publish-wait=soon"), "-publish-wait"},
		{"metrics address without a port", append(replace("store", "/s"), "-metrics-address=localhost"), "-metrics-address"},
		{"lease namespace on a node", append(replace("store", "/s"), "-leader-election-namespace=gitlfs-csi"), "-leader-election-namespace"},
		{"provisioner without a lease namespace", []string{"-provisioner"}, "-leader-election-namespace"},
		{"provisioner with a lease namespace that is no name", []string{"-provisioner", "-leader-election-namespace=Git_LFS"}, "-leader-election-namespace"},
		{"provisioner with the flags of a node", append(replace("store", "/s"), "-provisioner", "-leader-election-namespace=gitlfs-csi"), "-provisioner"},
		{"provisioner with a git user by name", []string{"-provisioner", "-leader-election-namespace=gitlfs-csi", "-git-user=git:git"}, "-git-user"},
		{"unknown flag", append(replace("store", "/s"), "-socket=/csi/csi.sock"), "-socket"},
		{"stray argument", append(replace("store", "/s"), "start"), `"start"`},
	} {
		if _, err := parseFlags(tt.args, io.Discard); err == nil || !strings.Contains(err.Error(), tt.flag) {
			t.Errorf("%s: want an error that names %s, got %v", tt.name, tt.flag, err)
		}
	}
}

// lockedBuffer collects the log of a running driver.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// testOptions returns the options of a driver with a store and a socket of its own.
func testOptions(t *testing.T) options {
	t.Helper()
	// A socket path is limited to about a hundred bytes, so it gets a short directory.
	socketDir, err := os.MkdirTemp("", "csi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(socketDir) })
	return options{
		endpoint:    "unix://" + filepath.Join(socketDir, "csi.sock"),
		nodeID:      "node-1",
		driverName:  "gitlfs-csi",
		storePath:   filepath.Join(t.TempDir(), "store"),
		publishWait: time.Minute,
	}
}

// freeAddress returns a local address nothing listens on.
func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func TestRun(t *testing.T) {
	o := testOptions(t)
	o.metricsAddress = freeAddress(t)
	config := kubetest.Config(t)

	// A socket that an earlier run left behind is in the way.
	stale, err := net.Listen("unix", o.socketPath())
	if err != nil {
		t.Fatal(err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}

	var logged lockedBuffer
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- run(ctx, o, config, slog.New(slog.NewJSONHandler(&logged, nil))) }()

	conn, err := grpc.NewClient(o.endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	callCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	identity := csipb.NewIdentityClient(conn)
	// The first call waits until the driver listens.
	probe, err := identity.Probe(callCtx, &csipb.ProbeRequest{}, grpc.WaitForReady(true))
	if err != nil || !probe.GetReady().GetValue() {
		select {
		case runErr := <-done:
			t.Fatalf("Probe: %v, %v; the driver stopped: %v", probe, err, runErr)
		default:
			t.Fatalf("Probe: %v, %v", probe, err)
		}
	}
	info, err := identity.GetPluginInfo(callCtx, &csipb.GetPluginInfoRequest{})
	if err != nil || info.GetName() != "gitlfs-csi" || info.GetVendorVersion() != version {
		t.Fatalf("GetPluginInfo: %v, %v", info, err)
	}
	nodeInfo, err := csipb.NewNodeClient(conn).NodeGetInfo(callCtx, &csipb.NodeGetInfoRequest{})
	if err != nil || nodeInfo.GetNodeId() != "node-1" {
		t.Fatalf("NodeGetInfo: %v, %v", nodeInfo, err)
	}

	resp, err := http.Get("http://" + o.metricsAddress + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	scraped, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("metrics: status %d, %v", resp.StatusCode, err)
	}
	for _, series := range []string{
		`gitlfs_csi_build_info{version="` + version + `"} 1`,
		`grpc_server_handled_total{grpc_code="OK",grpc_method="Probe",grpc_service="csi.v1.Identity",grpc_type="unary"} 1`,
		`grpc_server_handled_total{grpc_code="OK",grpc_method="NodePublishVolume",grpc_service="csi.v1.Node",grpc_type="unary"} 0`,
		"gitlfs_csi_store_volumes 0",
	} {
		if !strings.Contains(string(scraped), series+"\n") {
			t.Errorf("the metrics lack %s", series)
		}
	}

	// Told to stop, the driver ends without an error and takes its socket with it.
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the driver stopped with %v", err)
		}
	case <-time.After(stopWait + 10*time.Second):
		t.Fatal("the driver did not stop")
	}
	if _, err := os.Lstat(o.socketPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the socket is still there: %v", err)
	}
	if resp, err := http.Get("http://" + o.metricsAddress + "/metrics"); err == nil {
		resp.Body.Close()
		t.Fatal("the metrics are still served")
	}
	for _, message := range []string{"serving CSI", "serving metrics", "stopping"} {
		if !strings.Contains(logged.String(), message) {
			t.Errorf("the log lacks %q: %s", message, logged.String())
		}
	}
}

// What stops the driver from starting is reported at once.
func TestRunFails(t *testing.T) {
	config := kubetest.Config(t)
	log := slog.New(slog.DiscardHandler)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()

	for name, tt := range map[string]struct {
		change func(*options)
		want   string
	}{
		"store is a file":         {func(o *options) { o.storePath = file }, "not a directory"},
		"socket path is a file":   {func(o *options) { o.endpoint = "unix://" + file }, "is not a socket"},
		"driver name is no name":  {func(o *options) { o.driverName = "gitlfs csi" }, "not a valid CSI plugin name"},
		"metrics address is used": {func(o *options) { o.metricsAddress = taken.Addr().String() }, "address already in use"},
	} {
		t.Run(name, func(t *testing.T) {
			o := testOptions(t)
			tt.change(&o)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			err := run(ctx, o, config, log)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("want an error with %q, got %v", tt.want, err)
			}
			if ctx.Err() != nil {
				t.Fatal("the driver ran until the test's deadline")
			}
		})
	}
}
