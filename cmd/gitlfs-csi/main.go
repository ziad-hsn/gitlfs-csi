// Command gitlfs-csi is a CSI driver that mounts the files of a Git repository, those stored in
// Git LFS included, into pods as a read-only volume. On every node it serves the kubelet; with
// -provisioner it makes the volumes for claims instead.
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
	"strconv"
	"strings"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"

	"github.com/ziad-hsn/gitlfs-csi/internal/askpass"
	"github.com/ziad-hsn/gitlfs-csi/internal/git"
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
	gitUser        string
	kubeconfig     string
	publishWait    time.Duration
	provisioner    bool
	leaseNamespace string
	metricsAddress string
	showVersion    bool
}

// parseFlags reads the flags and checks them. An error names the flag it is about.
func parseFlags(args []string, usage io.Writer) (options, error) {
	var o options
	flags := flag.NewFlagSet("gitlfs-csi", flag.ContinueOnError)
	flags.SetOutput(usage)
	flags.StringVar(&o.endpoint, "endpoint", "", "Unix socket the CSI services listen on, as unix:///path/to/csi.sock (required)")
	flags.StringVar(&o.nodeID, "node-id", "", "name of the node the driver runs on (required)")
	flags.StringVar(&o.driverName, "driver-name", "gitlfs-csi", "name of the CSI driver, the one the CSIDriver object has")
	flags.StringVar(&o.storePath, "store", "", "absolute path of the directory that holds the files of the volumes on this node (required)")
	flags.StringVar(&o.gitUser, "git-user", "", "user and group that git runs as, as numeric uid:gid; the driver has to run as root to switch to them. Without it git runs as the driver's own user")
	flags.StringVar(&o.kubeconfig, "kubeconfig", "", "kubeconfig file to reach the API server with; without it the driver uses its service account")
	flags.DurationVar(&o.publishWait, "publish-wait", 90*time.Second, "how long NodePublishVolume waits for a clone before the kubelet has to call again; less than the kubelet's two minutes")
	flags.StringVar(&o.metricsAddress, "metrics-address", "", "address to serve Prometheus metrics on, as host:port; no metrics are served without it")
	flags.BoolVar(&o.provisioner, "provisioner", false, "make the volumes for the claims whose StorageClass names the driver, instead of serving a node; -endpoint, -node-id and -store are then not given")
	flags.StringVar(&o.leaseNamespace, "leader-election-namespace", "", "with -provisioner: namespace of the lease through which the provisioners of the driver agree on which of them works (required)")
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
	if o.driverName == "" {
		return errors.New("-driver-name must not be empty")
	}
	if o.provisioner {
		switch {
		case o.endpoint != "" || o.nodeID != "" || o.storePath != "":
			return errors.New("-provisioner: -endpoint, -node-id and -store are for a node")
		case o.leaseNamespace == "":
			return errors.New("-leader-election-namespace is required with -provisioner")
		case len(validation.IsDNS1123Label(o.leaseNamespace)) > 0:
			return fmt.Errorf("-leader-election-namespace %q: not a valid namespace name", o.leaseNamespace)
		}
	} else {
		switch path, isUnix := strings.CutPrefix(o.endpoint, "unix://"); {
		case o.endpoint == "":
			return errors.New("-endpoint is required")
		case !isUnix || !filepath.IsAbs(path):
			return fmt.Errorf("-endpoint %q: want unix:// followed by an absolute path", o.endpoint)
		}
		switch {
		case o.nodeID == "":
			return errors.New("-node-id is required")
		case o.storePath == "":
			return errors.New("-store is required")
		case !filepath.IsAbs(o.storePath):
			return fmt.Errorf("-store %q: want an absolute path", o.storePath)
		case o.publishWait <= 0 || o.publishWait >= kubeletTimeout:
			return fmt.Errorf("-publish-wait %s: want more than 0 and less than the kubelet's %s", o.publishWait, kubeletTimeout)
		case o.leaseNamespace != "":
			return errors.New("-leader-election-namespace is for -provisioner")
		}
	}
	if _, err := o.user(); err != nil {
		return err
	}
	if o.metricsAddress != "" {
		if _, _, err := net.SplitHostPort(o.metricsAddress); err != nil {
			return fmt.Errorf("-metrics-address %q: want host:port", o.metricsAddress)
		}
	}
	return nil
}

// user returns the user that -git-user names, or nil when the flag is not given.
func (o options) user() (*git.User, error) {
	if o.gitUser == "" {
		return nil, nil
	}
	uid, gid, found := strings.Cut(o.gitUser, ":")
	u, errUID := strconv.ParseUint(uid, 10, 32)
	g, errGID := strconv.ParseUint(gid, 10, 32)
	if !found || errUID != nil || errGID != nil {
		return nil, fmt.Errorf("-git-user %q: want numeric uid:gid", o.gitUser)
	}
	return &git.User{UID: uint32(u), GID: uint32(g)}, nil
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
	// Git starts this binary to ask for a user name or a password.
	if ran, status := askpass.Program(os.Args, os.Stdout, os.Stderr); ran {
		os.Exit(status)
	}
	o, err := parseFlags(os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gitlfs-csi:", err)
		os.Exit(2)
	}
	if o.showVersion {
		fmt.Println("gitlfs-csi", version)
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
	serve := run
	if o.provisioner {
		serve = runProvisioner
	}
	if err := serve(ctx, o, config, log); err != nil {
		log.Error("the driver stopped", "error", err)
		os.Exit(1)
	}
}
