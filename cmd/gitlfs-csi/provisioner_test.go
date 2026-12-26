package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ziad-hsn/gitlfs-csi/internal/kubetest"
	"github.com/ziad-hsn/gitlfs-csi/internal/settings"
)

// scraped returns what a running driver serves at /metrics, or "" when it serves nothing.
func scraped(address string) string {
	resp, err := http.Get("http://" + address + "/metrics")
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		return ""
	}
	return string(body)
}

// TestRunProvisioner runs the driver as it runs with -provisioner: it takes the lease, makes the
// volume for a claim, counts it in its metrics, and gives the lease up when it is told to stop.
// The claim names a commit, which the provisioner takes as it is, so no Git server is asked.
func TestRunProvisioner(t *testing.T) {
	config := kubetest.Config(t)
	client := kubetest.Client(t)
	ns := kubetest.Namespace(t)
	o := options{driverName: "gitlfs-csi", provisioner: true, leaseNamespace: ns, metricsAddress: freeAddress(t)}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	class := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "projects"}, Provisioner: "gitlfs-csi"}
	if _, err := client.StorageV1().StorageClasses().Create(ctx, class, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	commit := strings.Repeat("0123456789", 4)
	claim, err := client.CoreV1().PersistentVolumeClaims(ns).Create(ctx, &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "project", Annotations: map[string]string{
			settings.AnnotationPrefix + settings.Repository: "https://git.example.com/team/project.git",
			settings.AnnotationPrefix + settings.Commit:     commit,
			// What the cluster's volume controller adds to a claim whose StorageClass names a
			// provisioner.
			"volume.kubernetes.io/storage-provisioner": "gitlfs-csi",
		}},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &class.Name,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadOnlyMany},
			Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}

	var logged lockedBuffer
	running, stop := context.WithCancel(context.Background())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- runProvisioner(running, o, config, slog.New(slog.NewJSONHandler(&logged, nil))) }()

	// waitFor calls ready until it reports true, and fails the test when the provisioner stops
	// or a minute has passed.
	waitFor := func(what string, ready func() bool) {
		t.Helper()
		deadline := time.Now().Add(time.Minute)
		for !ready() {
			select {
			case err := <-done:
				t.Fatalf("waiting for %s: the provisioner stopped with %v; log: %s", what, err, logged.String())
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("waiting for %s; log: %s", what, logged.String())
			}
			time.Sleep(200 * time.Millisecond)
		}
	}

	// The provisioner sets the provisioning library up before it logs this, and setting it up
	// writes to the scheme that the test's client reads too.
	waitFor("the provisioner to be set up", func() bool { return strings.Contains(logged.String(), "waiting for the lease") })

	var volume *corev1.PersistentVolume
	waitFor("the claim's volume", func() bool {
		volume, err = client.CoreV1().PersistentVolumes().Get(ctx, "pvc-"+string(claim.UID), metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		return err == nil
	})
	if csi := volume.Spec.CSI; csi == nil || csi.Driver != "gitlfs-csi" || csi.VolumeHandle != volume.Name ||
		len(csi.VolumeAttributes) != 2 || csi.VolumeAttributes[settings.Commit] != commit {
		t.Errorf("the volume's source: %+v", volume.Spec.CSI)
	}
	if ref := volume.Spec.ClaimRef; ref == nil || ref.UID != claim.UID {
		t.Errorf("the volume is for %+v", volume.Spec.ClaimRef)
	}

	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	lease, err := client.CoordinationV1().Leases(ns).Get(ctx, "gitlfs-csi", metav1.GetOptions{})
	if err != nil || lease.Spec.HolderIdentity == nil || !strings.HasPrefix(*lease.Spec.HolderIdentity, host+"_") {
		t.Fatalf("the lease while running: %+v, %v", lease, err)
	}

	// The library counts the claim after it has stored the volume.
	counted := `controller_persistentvolumeclaim_provision_total{class="projects",source=""} 1`
	waitFor("the count of the claim", func() bool { return strings.Contains(scraped(o.metricsAddress), counted+"\n") })
	if body := scraped(o.metricsAddress); !strings.Contains(body, `gitlfs_csi_build_info{version="`+version+`"} 1`+"\n") {
		t.Errorf("the metrics lack the build: %s", body)
	}

	// Told to stop, the provisioner ends without an error, gives the lease up and stops serving
	// metrics.
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the provisioner stopped with %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the provisioner did not stop")
	}
	lease, err = client.CoordinationV1().Leases(ns).Get(ctx, "gitlfs-csi", metav1.GetOptions{})
	if err != nil || (lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity != "") {
		t.Fatalf("the lease after the stop: %+v, %v", lease.Spec, err)
	}
	if body := scraped(o.metricsAddress); body != "" {
		t.Fatal("the metrics are still served")
	}
	for _, message := range []string{"serving metrics", "waiting for the lease", "stopping"} {
		if !strings.Contains(logged.String(), message) {
			t.Errorf("the log lacks %q: %s", message, logged.String())
		}
	}
}

// A provisioner whose metrics address is taken stops at once with the cause.
func TestRunProvisionerFails(t *testing.T) {
	config := kubetest.Config(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	o := options{driverName: "gitlfs-csi", provisioner: true, leaseNamespace: kubetest.Namespace(t), metricsAddress: taken.Addr().String()}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err = runProvisioner(ctx, o, config, slog.New(slog.DiscardHandler))
	if err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Fatalf("want an error with %q, got %v", "address already in use", err)
	}
	if ctx.Err() != nil {
		t.Fatal("the provisioner ran until the test's deadline")
	}
}
