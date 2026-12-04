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
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ziad-hsn/gitlfs-csi/internal/csi"
	"github.com/ziad-hsn/gitlfs-csi/internal/lfs"
	"github.com/ziad-hsn/gitlfs-csi/internal/metrics"
	"github.com/ziad-hsn/gitlfs-csi/internal/repository"
	"github.com/ziad-hsn/gitlfs-csi/internal/store"
)

// stopWait is how long calls that are running get to finish once the driver has been told to
// stop. A pod is given thirty seconds to end by default, and the store still has to close.
const stopWait = 20 * time.Second

// run serves the CSI services and the metrics until ctx ends or one of the servers fails.
//
// When ctx ends, the driver accepts no more calls, lets the running ones finish for a while and
// then closes the store, which stops the fetches. What they have downloaded stays, and the
// fetches of the next start continue from it.
func run(ctx context.Context, o options, config *rest.Config, log *slog.Logger) error {
	m, err := metrics.New(version, log)
	if err != nil {
		return err
	}
	s, err := store.Open(o.storePath, store.WithRecorder(m),
		store.WithLFSOptions(lfs.WithConcurrency(o.lfsConcurrency), lfs.WithAttempts(o.lfsAttempts)))
	if err != nil {
		return err
	}
	defer s.Close()
	if err := m.WatchStore(s); err != nil {
		return err
	}

	scheme := runtime.NewScheme()
	if err := errors.Join(corev1.AddToScheme(scheme), repository.AddToScheme(scheme)); err != nil {
		return err
	}
	reader, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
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
		NodeID:       o.nodeID,
		Store:        s,
		Repositories: repository.NewReader(reader, o.namespace),
		PublishWait:  o.publishWait,
		Log:          log,
		Events:       broadcaster.NewRecorder(scheme, o.driverName),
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
		// The calls that are left wait for fetches; the kubelet calls again after the restart.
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
