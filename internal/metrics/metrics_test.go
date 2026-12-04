package metrics_test

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/ziad-hsn/gitlfs-csi/internal/csi"
	"github.com/ziad-hsn/gitlfs-csi/internal/git/gittest"
	"github.com/ziad-hsn/gitlfs-csi/internal/metrics"
	"github.com/ziad-hsn/gitlfs-csi/internal/volumes"
)

// The test clones from a real Git server with git.
func TestMain(m *testing.M) { gittest.Main(m) }

// logBuffer collects what the metrics log.
type logBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// scrape returns what the metrics endpoint serves.
func scrape(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("scrape: status %d, %v", resp.StatusCode, err)
	}
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
		t.Fatalf("scrape: Content-Type %q", got)
	}
	return string(body)
}

// value returns the value of one series of a scrape; ok is false when the series is not there.
func value(t *testing.T, scraped, series string) (v float64, ok bool) {
	t.Helper()
	for line := range strings.Lines(scraped) {
		rest, found := strings.CutPrefix(line, series+" ")
		if !found {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
		if err != nil {
			t.Fatalf("series %s: %v", series, err)
		}
		return v, true
	}
	return 0, false
}

// expect checks the values of series in a scrape.
func expect(t *testing.T, scraped string, want map[string]float64) {
	t.Helper()
	for series, w := range want {
		if got, ok := value(t, scraped, series); !ok || got != w {
			t.Errorf("%s is %v (present: %v), want %v", series, got, ok, w)
		}
	}
}

func TestMetrics(t *testing.T) {
	var logged logBuffer
	m, err := metrics.New("1.2.3", slog.New(slog.NewTextHandler(&logged, nil)))
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "store")
	s, err := volumes.Open(root, gittest.Runner(t, 0), volumes.WithRecorder(m))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := m.WatchStore(s); err != nil {
		t.Fatal(err)
	}
	endpoint := httptest.NewServer(m.Handler())
	t.Cleanup(endpoint.Close)

	// A gRPC server that counts its calls.
	identity, err := csi.NewIdentity("gitlfs-csi", "1.2.3", s)
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(m.ServerOption())
	csipb.RegisterIdentityServer(server, identity)
	m.Initialize(server)
	// A socket path is limited to about a hundred bytes, so it gets a short directory.
	socketDir, err := os.MkdirTemp("", "csi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(socketDir) })
	listener, err := net.Listen("unix", filepath.Join(socketDir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		if err := server.Serve(listener); err != nil {
			t.Errorf("gRPC server: %v", err)
		}
	}()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("unix://"+listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	calls := csipb.NewIdentityClient(conn)

	const (
		succeeded = `gitlfs_csi_clone_duration_seconds_count{result="success"}`
		failed    = `gitlfs_csi_clone_duration_seconds_count{result="failure"}`
		onNode    = "gitlfs_csi_store_volumes"
		build     = `gitlfs_csi_build_info{version="1.2.3"}`
		probeOK   = `grpc_server_handled_total{grpc_code="OK",grpc_method="Probe",grpc_service="csi.v1.Identity",grpc_type="unary"}`
		probeNo   = `grpc_server_handled_total{grpc_code="FailedPrecondition",grpc_method="Probe",grpc_service="csi.v1.Identity",grpc_type="unary"}`
	)

	// Before anything has happened every series is there, at zero.
	expect(t, scrape(t, endpoint.URL), map[string]float64{
		succeeded: 0, failed: 0, onNode: 0, build: 1, probeOK: 0, probeNo: 0,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	// One clone that succeeds and one that fails.
	repo := gittest.Repositories(t)[0]
	source := volumes.Source{URL: repo.URL, Commit: repo.NonTip[0], Credentials: gittest.Credentials(t)}
	for _, volume := range []string{"volume-1", "volume-2"} {
		if err := s.AddReference(volume, "/pods/"+volume+"/target"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Ensure(ctx, "volume-1", source); err != nil {
		t.Fatal(err)
	}
	source.Commit = strings.Repeat("ab", 20)
	if _, err := s.Ensure(ctx, "volume-2", source); err == nil {
		t.Fatal("cloning a commit the server does not have succeeded")
	}

	// Two calls that succeed and one that fails.
	if _, err := calls.Probe(ctx, &csipb.ProbeRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := calls.Probe(ctx, &csipb.ProbeRequest{}); err != nil {
		t.Fatal(err)
	}
	working, away := filepath.Join(root, "tmp"), filepath.Join(root, "away")
	if err := os.Rename(working, away); err != nil {
		t.Fatal(err)
	}
	_, err = calls.Probe(ctx, &csipb.ProbeRequest{})
	if renameErr := os.Rename(away, working); renameErr != nil {
		t.Fatal(renameErr)
	}
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Probe with a store that cannot be written: %v", err)
	}

	scraped := scrape(t, endpoint.URL)
	expect(t, scraped, map[string]float64{
		succeeded: 1, failed: 1, onNode: 1, build: 1, probeOK: 2, probeNo: 1,
	})
	// The clone that succeeded took some time, and the runtime's own metrics are served too.
	if sum, ok := value(t, scraped, `gitlfs_csi_clone_duration_seconds_sum{result="success"}`); !ok || sum <= 0 {
		t.Errorf("the duration of the successful clone is %v", sum)
	}
	for _, series := range []string{"go_goroutines", "process_open_fds"} {
		if _, ok := value(t, scraped, series); !ok {
			t.Errorf("no series %s", series)
		}
	}

	// When the store cannot be read, its gauge is left out and logged; the rest is served.
	kept, hidden := filepath.Join(root, "volumes"), filepath.Join(root, "hidden")
	if err := os.Rename(kept, hidden); err != nil {
		t.Fatal(err)
	}
	scraped = scrape(t, endpoint.URL)
	if err := os.Rename(hidden, kept); err != nil {
		t.Fatal(err)
	}
	if _, ok := value(t, scraped, onNode); ok {
		t.Error("the store's gauge is served although the store could not be read")
	}
	expect(t, scraped, map[string]float64{succeeded: 1, failed: 1, probeOK: 2})
	if !strings.Contains(logged.String(), filepath.Join(root, "volumes")) {
		t.Errorf("the failure to read the store is not in the log: %q", logged.String())
	}
}

func TestNewNeedsALogger(t *testing.T) {
	if _, err := metrics.New("1.2.3", nil); err == nil {
		t.Fatal("metrics without a logger were accepted")
	}
}
