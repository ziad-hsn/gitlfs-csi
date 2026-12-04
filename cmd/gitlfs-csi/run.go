package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"

	"github.com/ziad-hsn/gitlfs-csi/internal/askpass"
	"github.com/ziad-hsn/gitlfs-csi/internal/credentials"
	"github.com/ziad-hsn/gitlfs-csi/internal/csi"
	"github.com/ziad-hsn/gitlfs-csi/internal/git"
	"github.com/ziad-hsn/gitlfs-csi/internal/metrics"
	"github.com/ziad-hsn/gitlfs-csi/internal/volumes"
)

// stopWait is how long calls that are running get to finish once the driver has been told to
// stop. A pod is given thirty seconds to end by default, and the store still has to close.
const stopWait = 20 * time.Second

// run serves the CSI services and the metrics until ctx ends or one of the servers fails.
//
// When ctx ends, the driver accepts no more calls, lets the running ones finish for a while and
// then closes the store, which stops the clones. A clone that was stopped starts again when the
// kubelet next calls for its volume.
func run(ctx context.Context, o options, config *rest.Config, log *slog.Logger) error {
	m, err := metrics.New(version, log)
	if err != nil {
		return err
	}
	user, err := o.user()
	if err != nil {
		return err
	}
	// What git writes is read by the pods that mount it, whatever umask the driver was started
	// with.
	syscall.Umask(0o022)
	answers, closeAnswers, err := listenAskpass(user)
	if err != nil {
		return err
	}
	defer closeAnswers()
	self, err := os.Executable()
	if err != nil {
		return err
	}
	runner, err := git.New(git.Options{User: user, Askpass: answers, AskpassProgram: self, Log: log})
	if err != nil {
		return err
	}
	s, err := volumes.Open(o.storePath, runner, volumes.WithRecorder(m))
	if err != nil {
		return err
	}
	defer s.Close()
	if err := m.WatchStore(s); err != nil {
		return err
	}

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return err
	}
	broadcaster := events.NewBroadcaster(&events.EventSinkImpl{Interface: clientset.EventsV1()})
	defer broadcaster.Shutdown()
	if err := broadcaster.StartRecordingToSinkWithContext(ctx); err != nil {
		return err
	}

	identity, err := csi.NewIdentity(o.driverName, version, s)
	if err != nil {
		return err
	}
	node, err := csi.NewNode(csi.NodeOptions{
		NodeID:      o.nodeID,
		Volumes:     s,
		Credentials: credentials.NewReader(clientset, log),
		PublishWait: o.publishWait,
		Log:         log,
		Events:      broadcaster.NewRecorder(scheme.Scheme, o.driverName),
	})
	if err != nil {
		return err
	}
	server := grpc.NewServer(m.ServerOption())
	csipb.RegisterIdentityServer(server, identity)
	csipb.RegisterNodeServer(server, node)
	m.Initialize(server)

	socket, err := listen(o.socketPath())
	if err != nil {
		return err
	}
	// Each server reports once, when it has stopped serving.
	stopped := make(chan error, 2)
	go func() { stopped <- server.Serve(socket) }()
	log.Info("serving CSI", "socket", o.socketPath(), "driver", o.driverName, "node", o.nodeID, "version", version)

	var metricsServer *http.Server
	if o.metricsAddress != "" {
		mux := http.NewServeMux()
		mux.Handle("/metrics", m.Handler())
		metricsServer = &http.Server{Addr: o.metricsAddress, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		go func() { stopped <- metricsServer.ListenAndServe() }()
		log.Info("serving metrics", "address", o.metricsAddress)
	}

	select {
	case <-ctx.Done():
		err = nil
	case err = <-stopped:
		err = fmt.Errorf("a server stopped: %w", err)
	}

	log.Info("stopping")
	graceful := make(chan struct{})
	go func() {
		server.GracefulStop()
		close(graceful)
	}()
	select {
	case <-graceful:
	case <-time.After(stopWait):
		// The calls that are left wait for clones; the kubelet calls again after the restart.
		server.Stop()
	}
	if metricsServer != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if shutdownErr := metricsServer.Shutdown(closeCtx); shutdownErr != nil && err == nil {
			err = shutdownErr
		}
	}
	return err
}

// listenAskpass starts the server that answers git's questions for credentials, on a socket in
// a new directory that git, as the user it runs as, can reach and no other user can connect
// to. The returned function stops the server and removes the directory.
func listenAskpass(user *git.User) (*askpass.Server, func(), error) {
	dir, err := os.MkdirTemp("", "gitlfs-csi-")
	if err != nil {
		return nil, nil, err
	}
	socket := filepath.Join(dir, "askpass.sock")
	server, err := askpass.Listen(socket)
	if err != nil {
		os.RemoveAll(dir)
		return nil, nil, err
	}
	stop := func() {
		server.Close()
		os.RemoveAll(dir)
	}
	// Others may pass through the directory; only the owner of the socket may connect to it.
	err = errors.Join(os.Chmod(dir, 0o711), os.Chmod(socket, 0o600))
	if err == nil && user != nil {
		err = os.Chown(socket, int(user.UID), int(user.GID))
	}
	if err != nil {
		stop()
		return nil, nil, err
	}
	return server, stop, nil
}

// listen opens the Unix socket of the CSI services. A socket that an earlier run of the driver
// left at the path is removed first; anything else at the path is an error.
func listen(path string) (net.Listener, error) {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	case info.Mode()&fs.ModeSocket == 0:
		return nil, fmt.Errorf("%s exists and is not a socket", path)
	default:
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	return net.Listen("unix", path)
}
