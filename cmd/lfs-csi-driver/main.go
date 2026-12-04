// Command lfs-csi-driver is a node-only CSI driver that mounts a Git LFS repository at a pinned
// commit into pods as a read-only inline ephemeral volume.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"

	"github.com/ziad-hsn/gitlfs-csi/internal/lfs"
)

// version is the version of the driver. A release build sets it with
// -ldflags "-X main.version=...".
var version = "development"

// kubeletTimeout is how long the kubelet waits for the answer to a CSI call.
const kubeletTimeout = 2 * time.Minute

// options are the settings of the driver, one per flag.
type options struct {
	endpoint       string
	nodeID         string
	driverName     string
	storePath      string
	namespace      string
	kubeconfig     string
	lfsConcurrency int
	lfsAttempts    int
	publishWait    time.Duration
	metricsAddress string
	showVersion    bool
}

// parseFlags reads the flags and checks them. An error names the flag it is about.
func parseFlags(args []string, usage io.Writer) (options, error) {
	var o options
	flags := flag.NewFlagSet("lfs-csi-driver", flag.ContinueOnError)
	flags.SetOutput(usage)
	flags.StringVar(&o.endpoint, "endpoint", "", "Unix socket the CSI services listen on, as unix:///path/to/csi.sock (required)")
	flags.StringVar(&o.nodeID, "node-id", "", "name of the node the driver runs on (required)")
	flags.StringVar(&o.driverName, "driver-name", "", "name of the CSI driver, the one the CSIDriver object has (required)")
	flags.StringVar(&o.storePath, "store", "", "absolute path of the directory that holds the fetched objects and trees (required)")
	flags.StringVar(&o.namespace, "namespace", "", "namespace of the driver, which holds the Secrets that LFSRepository objects name (required)")
	flags.StringVar(&o.kubeconfig, "kubeconfig", "", "kubeconfig file to reach the API server with; without it the driver uses its service account")
	flags.IntVar(&o.lfsConcurrency, "lfs-concurrency", lfs.DefaultConcurrency, "LFS objects one fetch downloads at the same time")
	flags.IntVar(&o.lfsAttempts, "lfs-attempts", lfs.DefaultAttempts, "tries per LFS object and per batch request before a fetch fails")
	flags.DurationVar(&o.publishWait, "publish-wait", 90*time.Second, "how long NodePublishVolume waits for a fetch before the kubelet has to call again; less than the kubelet's two minutes")
	flags.StringVar(&o.metricsAddress, "metrics-address", "", "address to serve Prometheus metrics on, as host:port; no metrics are served without it")
	flags.BoolVar(&o.showVersion, "version", false, "print the version and exit")
	if err := flags.Parse(args); err != nil {
		return o, err
	}
	if flags.NArg() > 0 {
		return o, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if o.showVersion {
		return o, nil
	}
	return o, o.validate()
}

func (o options) validate() error {
	switch path, isUnix := strings.CutPrefix(o.endpoint, "unix://"); {
	case o.endpoint == "":
		return errors.New("-endpoint is required")
	case !isUnix || !filepath.IsAbs(path):
		return fmt.Errorf("-endpoint %q: want unix:// followed by an absolute path", o.endpoint)
	}
	switch {
	case o.nodeID == "":
		return errors.New("-node-id is required")
	case o.driverName == "":
		return errors.New("-driver-name is required")
	case o.storePath == "":
		return errors.New("-store is required")
	case !filepath.IsAbs(o.storePath):
		return fmt.Errorf("-store %q: want an absolute path", o.storePath)
	case o.namespace == "":
		return errors.New("-namespace is required")
	case len(validation.IsDNS1123Label(o.namespace)) > 0:
		return fmt.Errorf("-namespace %q: not a valid namespace name", o.namespace)
	case o.lfsConcurrency < 1:
		return fmt.Errorf("-lfs-concurrency %d: want at least 1", o.lfsConcurrency)
	case o.lfsAttempts < 1:
		return fmt.Errorf("-lfs-attempts %d: want at least 1", o.lfsAttempts)
	case o.publishWait <= 0 || o.publishWait >= kubeletTimeout:
		return fmt.Errorf("-publish-wait %s: want more than 0 and less than the kubelet's %s", o.publishWait, kubeletTimeout)
	}
	if o.metricsAddress != "" {
		if _, _, err := net.SplitHostPort(o.metricsAddress); err != nil {
			return fmt.Errorf("-metrics-address %q: want host:port", o.metricsAddress)
		}
	}
	return nil
}

// socketPath returns the path of the socket that -endpoint names.
func (o options) socketPath() string {
	return strings.TrimPrefix(o.endpoint, "unix://")
}

// clusterConfig returns how to reach the API server: with the kubeconfig file if one is given,
// with the service account of the pod otherwise.
func clusterConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	return rest.InClusterConfig()
}

func main() {
	o, err := parseFlags(os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "lfs-csi-driver:", err)
		os.Exit(2)
	}
	if o.showVersion {
		fmt.Println("lfs-csi-driver", version)
		return
	}

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	// The Kubernetes client libraries log through klog.
	klog.SetSlogLogger(log)
	config, err := clusterConfig(o.kubeconfig)
	if err != nil {
		log.Error("no way to reach the API server", "error", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := run(ctx, o, config, log); err != nil {
		log.Error("the driver stopped", "error", err)
		os.Exit(1)
	}
}
