package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/sig-storage-lib-external-provisioner/v13/controller"
	librarymetrics "sigs.k8s.io/sig-storage-lib-external-provisioner/v13/controller/metrics"

	"github.com/ziad-hsn/gitlfs-csi/internal/credentials"
	"github.com/ziad-hsn/gitlfs-csi/internal/git"
	"github.com/ziad-hsn/gitlfs-csi/internal/metrics"
	"github.com/ziad-hsn/gitlfs-csi/internal/provisioner"
)

// runProvisioner makes the volumes for claims, and serves the metrics, until ctx ends or one of
// the two fails. It mounts nothing and needs no rights on a node.
func runProvisioner(ctx context.Context, o options, config *rest.Config, log *slog.Logger) error {
	m, err := metrics.New(version, log)
	if err != nil {
		return err
	}
	// What the provisioning library counts: claims served, volumes deleted, and how long each took.
	counted := librarymetrics.New("controller")
	err = m.Register(counted.PersistentVolumeClaimProvisionTotal, counted.PersistentVolumeClaimProvisionFailedTotal,
		counted.PersistentVolumeClaimProvisionDurationSeconds, counted.PersistentVolumeDeleteTotal,
		counted.PersistentVolumeDeleteFailedTotal, counted.PersistentVolumeDeleteDurationSeconds)
	if err != nil {
		return err
	}
	user, err := o.user()
	if err != nil {
		return err
	}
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
	// What git writes while it looks up a branch or tag. Git, as the user it runs as, has to
	// get through the directory to the one that is made for each lookup.
	scratch, err := os.MkdirTemp("", "gitlfs-csi-lookups-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	if err := os.Chmod(scratch, 0o711); err != nil {
		return err
	}

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return err
	}
	broadcaster := events.NewBroadcaster(&events.EventSinkImpl{Interface: clientset.EventsV1()})
	defer broadcaster.Shutdown()
	p, err := provisioner.New(provisioner.Options{
		DriverName:  o.driverName,
		Git:         runner,
		Credentials: credentials.NewReader(clientset, log),
		Scratch:     scratch,
		Log:         log,
		Events:      broadcaster.NewRecorder(scheme.Scheme, o.driverName),
	})
	if err != nil {
		return err
	}
	// Before anything uses the clientset: setting the library up writes to the scheme that all
	// clients read.
	provisionController := p.Controller(ctx, clientset, controller.MetricsInstance(counted))
	if err := broadcaster.StartRecordingToSinkWithContext(ctx); err != nil {
		return err
	}
	identity, err := newIdentity()
	if err != nil {
		return err
	}

	// Each of the two reports once, when it has stopped.
	stopped := make(chan error, 2)
	var metricsServer *http.Server
	if o.metricsAddress != "" {
		mux := http.NewServeMux()
		mux.Handle("/metrics", m.Handler())
		metricsServer = &http.Server{Addr: o.metricsAddress, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		go func() { stopped <- fmt.Errorf("the metrics server stopped: %w", metricsServer.ListenAndServe()) }()
		log.Info("serving metrics", "address", o.metricsAddress)
	}
	serving, stop := context.WithCancel(ctx)
	defer stop()
	provisioned := make(chan error, 1)
	go func() {
		err := p.Run(serving, clientset, provisionController, o.leaseNamespace, identity)
		provisioned <- err
		stopped <- err
	}()
	log.Info("waiting for the lease", "namespace", o.leaseNamespace, "driver", o.driverName, "identity", identity, "version", version)

	err = <-stopped
	log.Info("stopping")
	// Whichever stopped first, the provisioner gives up its lease before the process ends.
	stop()
	if provisionErr := <-provisioned; err == nil {
		err = provisionErr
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

// newIdentity names this provisioner among the provisioners of the driver: the host name, which
// in a pod is the pod's name, and a random part for two that share one.
func newIdentity() (string, error) {
	host, err := os.Hostname()
	if err != nil {
		return "", err
	}
	random := make([]byte, 4)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	return host + "_" + hex.EncodeToString(random), nil
}
