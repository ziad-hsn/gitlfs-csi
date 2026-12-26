// Package provisioner makes the PersistentVolume for a claim that asks the driver for one.
//
// The claim's annotations say which repository and what of it: the names of package settings
// after its prefix. The volume gets the settings as volume attributes, with a branch or a tag
// replaced by the commit it points at when the volume is made. Every pod on every node then
// sees the same commit for as long as the claim exists.
package provisioner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"sigs.k8s.io/sig-storage-lib-external-provisioner/v13/controller"

	"github.com/ziad-hsn/gitlfs-csi/internal/credentials"
	"github.com/ziad-hsn/gitlfs-csi/internal/failure"
	"github.com/ziad-hsn/gitlfs-csi/internal/git"
	"github.com/ziad-hsn/gitlfs-csi/internal/settings"
)

// ServiceAccount is the name, after settings.AnnotationPrefix, of the annotation in which a
// claim names the ServiceAccount whose Secrets hold the credential for looking up its branch or
// tag. A claim without it uses the ServiceAccount "default" of its namespace, the one a pod runs
// as when it names none.
const ServiceAccount = "service-account"

const defaultServiceAccount = "default"

// How the provisioners of one driver agree on which of them works. The times are the defaults
// of the Kubernetes provisioning library.
const (
	leaseDuration = 15 * time.Second
	renewDeadline = 10 * time.Second
	retryPeriod   = 2 * time.Second
)

// Resolver finds the commit a request stands for; *git.Runner is one.
type Resolver interface {
	Resolve(ctx context.Context, req git.Request) (string, error)
}

// Options configures a Provisioner.
type Options struct {
	// DriverName is the name of the CSI driver: the provisioner that StorageClasses name, and
	// the driver of the volumes that are made.
	DriverName string
	// Git looks up the commit of a branch or tag.
	Git Resolver
	// Credentials finds what a claim's ServiceAccount may use to sign in to the Git server.
	Credentials *credentials.Reader
	// Scratch is an existing directory for what git writes during a lookup.
	Scratch string
	// Log receives the claims that get no volume, with the whole error.
	Log *slog.Logger
	// Events records on a claim what its ServiceAccount lacks.
	Events events.EventRecorder
}

// Provisioner makes volumes for claims. It is safe for concurrent use.
type Provisioner struct {
	driverName  string
	git         Resolver
	credentials *credentials.Reader
	scratch     string
	log         *slog.Logger
	events      events.EventRecorder
}

// New returns a Provisioner.
func New(o Options) (*Provisioner, error) {
	switch {
	case o.DriverName == "":
		return nil, errors.New("the provisioner needs the driver's name")
	case o.Git == nil:
		return nil, errors.New("the provisioner needs git")
	case o.Credentials == nil:
		return nil, errors.New("the provisioner needs a reader of credentials")
	case !filepath.IsAbs(o.Scratch):
		return nil, fmt.Errorf("the provisioner's scratch directory %q is not an absolute path", o.Scratch)
	case o.Log == nil:
		return nil, errors.New("the provisioner needs a logger")
	case o.Events == nil:
		return nil, errors.New("the provisioner needs an event recorder")
	}
	return &Provisioner{driverName: o.DriverName, git: o.Git, credentials: o.Credentials, scratch: o.Scratch, log: o.Log, events: o.Events}, nil
}

// Provision returns the volume for a claim. The provisioning library writes the error of a
// claim that gets none into an event on the claim, where everyone who can see the claim reads
// it; the error returned is therefore made of known parts only, and the whole one is logged.
func (p *Provisioner) Provision(ctx context.Context, options controller.ProvisionOptions) (*corev1.PersistentVolume, controller.ProvisioningState, error) {
	volume, err := p.volume(ctx, options)
	if err != nil {
		_, message := failure.Describe(err)
		p.log.Warn("a claim gets no volume", "namespace", options.PVC.Namespace, "claim", options.PVC.Name, "error", err)
		return nil, controller.ProvisioningFinished, errors.New(message)
	}
	return volume, controller.ProvisioningFinished, nil
}

// Delete has nothing to remove: a volume is a name for one commit of a repository. What a node
// holds of it goes when the last pod that uses it there is gone.
func (p *Provisioner) Delete(context.Context, *corev1.PersistentVolume) error { return nil }

// fromAnnotations takes the driver's annotations of a claim apart: the settings by their names,
// and the ServiceAccount. Another annotation under the driver's prefix is an error.
func fromAnnotations(annotations map[string]string) (values map[string]string, account string, err error) {
	values, account = map[string]string{}, defaultServiceAccount
	var unknown []string
	for key, value := range annotations {
		name, ours := strings.CutPrefix(key, settings.AnnotationPrefix)
		switch {
		case !ours:
		case name == ServiceAccount:
			account = value
		case slices.Contains(settings.Names, name):
			values[name] = value
		default:
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return nil, "", fmt.Errorf("unknown annotations: %s (after %s the driver takes %s, %s)",
			strings.Join(unknown, ", "), settings.AnnotationPrefix, strings.Join(settings.Names, ", "), ServiceAccount)
	}
	if len(validation.IsDNS1123Subdomain(account)) > 0 {
		return nil, "", fmt.Errorf("annotation %s%s: %q is not a valid ServiceAccount name", settings.AnnotationPrefix, ServiceAccount, account)
	}
	return values, account, nil
}

// volume builds the volume for a claim: the claim's settings, with the commit that its branch
// or tag points at now.
func (p *Provisioner) volume(ctx context.Context, options controller.ProvisionOptions) (*corev1.PersistentVolume, error) {
	claim, class := options.PVC, options.StorageClass
	switch {
	case claim.Spec.Selector != nil:
		return nil, errors.New("the claim has a selector; a volume that is made for a claim cannot be chosen by its labels")
	case claim.Spec.VolumeMode != nil && *claim.Spec.VolumeMode != corev1.PersistentVolumeFilesystem:
		return nil, fmt.Errorf("the claim asks for volume mode %s; the volume is a directory tree", *claim.Spec.VolumeMode)
	case len(class.MountOptions) > 0:
		return nil, fmt.Errorf("StorageClass %s sets mount options, which the driver does not take", class.Name)
	}
	values, account, err := fromAnnotations(claim.Annotations)
	if err != nil {
		return nil, err
	}
	wanted, err := settings.Parse(values)
	if err != nil {
		return nil, fmt.Errorf("annotations after %s: %w", settings.AnnotationPrefix, err)
	}
	// What the volume carries has no name that moves.
	fixed := settings.Settings{Repository: wanted.Repository, Commit: wanted.Commit, LFSURL: wanted.LFSURL, NoProgress: wanted.NoProgress}
	if wanted.Branch != "" || wanted.Tag != "" {
		if fixed.Commit, err = p.lookUp(ctx, claim, options.PVName, account, wanted); err != nil {
			return nil, err
		}
	}

	reclaim := corev1.PersistentVolumeReclaimDelete
	if class.ReclaimPolicy != nil {
		reclaim = *class.ReclaimPolicy
	}
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: options.PVName},
		Spec: corev1.PersistentVolumeSpec{
			Capacity: corev1.ResourceList{corev1.ResourceStorage: claim.Spec.Resources.Requests[corev1.ResourceStorage]},
			PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{
				Driver:           p.driverName,
				VolumeHandle:     options.PVName,
				VolumeAttributes: fixed.Attributes(),
			}},
			AccessModes:                   claim.Spec.AccessModes,
			PersistentVolumeReclaimPolicy: reclaim,
			StorageClassName:              class.Name,
			VolumeMode:                    claim.Spec.VolumeMode,
		},
	}, nil
}

// lookUp asks the Git server which commit the branch or tag of a claim points at, or whether
// the claim's commit is on its branch, with the credentials of the claim's ServiceAccount.
func (p *Provisioner) lookUp(ctx context.Context, claim *corev1.PersistentVolumeClaim, volumeName, account string, wanted settings.Settings) (string, error) {
	found, err := p.credentials.ForServiceAccount(ctx, claim.Namespace, account)
	if err != nil {
		return "", err
	}
	if len(found.Missing) > 0 {
		p.events.Eventf(claim, nil, corev1.EventTypeWarning, "SecretNotFound", "LookUp",
			"ServiceAccount %s links to Secrets that do not exist: %s", account, strings.Join(found.Missing, ", "))
	}
	req := wanted.Request()
	req.Credentials = found.Credentials
	req.Scratch = filepath.Join(p.scratch, volumeName)
	// A lookup that was cut short can have left the directory.
	if err := os.RemoveAll(req.Scratch); err != nil {
		return "", err
	}
	return p.git.Resolve(ctx, req)
}

// Controller sets the provisioning library up for p; Run runs what it returns. library holds
// settings that are passed on to the library. Setting it up writes to client-go's shared scheme,
// which every Kubernetes client of the process reads: Controller is called before anything in the
// process uses a client, as the kubernetes-csi provisioner sets its controller up in main.
func (p *Provisioner) Controller(ctx context.Context, client kubernetes.Interface, library ...func(*controller.ProvisionController) error) *controller.ProvisionController {
	// The library's own leader election ends the process when it stops, so it stays off, as in
	// the kubernetes-csi provisioner, and Run holds the lease.
	library = append(library[:len(library):len(library)], controller.LeaderElection(false))
	return controller.NewProvisionController(ctx, client, p.driverName, p, library...)
}

// Run makes volumes for claims with provisionController, from Controller, until ctx ends.
// Several provisioners of one driver may run; the one that holds the lease in namespace works and
// the others wait for it. identity tells them apart. Run returns an error when it stops for
// another reason than ctx.
func (p *Provisioner) Run(ctx context.Context, client kubernetes.Interface, provisionController *controller.ProvisionController, namespace, identity string) error {
	lock, err := resourcelock.New(resourcelock.LeasesResourceLock, namespace, strings.ToLower(p.driverName),
		client.CoreV1(), client.CoordinationV1(), resourcelock.ResourceLockConfig{Identity: identity})
	if err != nil {
		return err
	}
	leading := make(chan context.Context, 1)
	elector, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
		Lock:            lock,
		LeaseDuration:   leaseDuration,
		RenewDeadline:   renewDeadline,
		RetryPeriod:     retryPeriod,
		ReleaseOnCancel: true,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(while context.Context) { leading <- while },
			OnStoppedLeading: func() {},
		},
	})
	if err != nil {
		return err
	}
	elected := make(chan struct{})
	go func() {
		defer close(elected)
		elector.Run(ctx)
	}()
	select {
	case while := <-leading:
		p.log.Info("making volumes for claims", "provisioner", p.driverName, "identity", identity)
		provisionController.Run(while)
		<-elected
	case <-elected:
	}
	if ctx.Err() == nil {
		return errors.New("the provisioner lost its lease")
	}
	return nil
}
