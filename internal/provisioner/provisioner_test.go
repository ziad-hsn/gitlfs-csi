package provisioner

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/sig-storage-lib-external-provisioner/v13/controller"

	"github.com/ziad-hsn/gitlfs-csi/internal/credentials"
	"github.com/ziad-hsn/gitlfs-csi/internal/git/gittest"
	"github.com/ziad-hsn/gitlfs-csi/internal/kubetest"
	"github.com/ziad-hsn/gitlfs-csi/internal/settings"
)

func TestMain(m *testing.M) {
	gittest.Askpass()
	code := m.Run()
	if err := kubetest.Stop(); err != nil {
		fmt.Fprintln(os.Stderr, "stopping the API server:", err)
		code = 1
	}
	os.Exit(code)
}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// lockedBuffer collects the log of a provisioner for a test to read.
type lockedBuffer struct {
	written atomic.Pointer[string]
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	for {
		old := b.written.Load()
		next := string(p)
		if old != nil {
			next = *old + next
		}
		if b.written.CompareAndSwap(old, &next) {
			return len(p), nil
		}
	}
}

func (b *lockedBuffer) String() string {
	if s := b.written.Load(); s != nil {
		return *s
	}
	return ""
}

// testProvisioner returns a provisioner of the driver "gitlfs-csi" that runs git and reads the
// API server of the tests, the directory it gives git, and its log.
func testProvisioner(t *testing.T) (*Provisioner, string, *lockedBuffer) {
	t.Helper()
	logged := &lockedBuffer{}
	log := slog.New(slog.NewTextHandler(logged, nil))
	scratch := t.TempDir()
	p, err := New(Options{
		DriverName:  "gitlfs-csi",
		Git:         gittest.Runner(t, 0),
		Credentials: credentials.NewReader(kubetest.Client(t), log),
		Scratch:     scratch,
		Log:         log,
		Events:      kubetest.Recorder(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	return p, scratch, logged
}

// The ServiceAccounts of a namespace of the tests.
const (
	// accountWithSecret links to a Secret with the credential of the test server.
	accountWithSecret = "git-reader"
	// The namespace's "default" ServiceAccount links to nothing.
)

// testNamespace creates a namespace with a "default" ServiceAccount that links to nothing and
// one that links to a Secret with the credential of the test server.
func testNamespace(t *testing.T) string {
	t.Helper()
	ns := kubetest.Namespace(t)
	client := kubetest.Client(t).CoreV1()
	server := gittest.Credentials(t)[0]
	_, err := client.Secrets(ns).Create(testCtx(t), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "git-server", Annotations: map[string]string{credentials.AnnotationPrefix + "0": server.URL}},
		Type:       corev1.SecretTypeBasicAuth,
		StringData: map[string]string{corev1.BasicAuthUsernameKey: server.Username, corev1.BasicAuthPasswordKey: server.Password},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for name, secrets := range map[string][]corev1.ObjectReference{defaultServiceAccount: nil, accountWithSecret: {{Name: "git-server"}}} {
		account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name}, Secrets: secrets}
		if _, err := client.ServiceAccounts(ns).Create(testCtx(t), account, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	return ns
}

// claims numbers the claims of the tests.
var claims atomic.Int64

// claim returns a claim of namespace with the given annotations after the driver's prefix, as
// the API server would hold it.
func claim(namespace string, annotations map[string]string) *corev1.PersistentVolumeClaim {
	n := claims.Add(1)
	c := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace, Name: fmt.Sprintf("files-%d", n),
			UID:         types.UID(fmt.Sprintf("%08x-0000-4000-8000-000000000000", n)),
			Annotations: map[string]string{"example.test/owner": "team"},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadOnlyMany},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
		},
	}
	for name, value := range annotations {
		c.Annotations[settings.AnnotationPrefix+name] = value
	}
	return c
}

func class() *storagev1.StorageClass {
	retain := corev1.PersistentVolumeReclaimRetain
	return &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "repositories"}, Provisioner: "gitlfs-csi", ReclaimPolicy: &retain}
}

// provision calls Provision for a claim as the provisioning library does.
func provision(t *testing.T, p *Provisioner, c *corev1.PersistentVolumeClaim, sc *storagev1.StorageClass) (*corev1.PersistentVolume, error) {
	t.Helper()
	volume, state, err := p.Provision(testCtx(t), controller.ProvisionOptions{StorageClass: sc, PVName: "pvc-" + string(c.UID), PVC: c})
	if state != controller.ProvisioningFinished {
		t.Fatalf("state %q, want %q", state, controller.ProvisioningFinished)
	}
	return volume, err
}

// empty fails the test unless git left nothing in the directory it was given.
func empty(t *testing.T, scratch string) {
	t.Helper()
	left, err := os.ReadDir(scratch)
	if err != nil || len(left) != 0 {
		t.Fatalf("left in git's directory: %v, %v", left, err)
	}
}

func TestProvisionWritesTheSettingsIntoTheVolume(t *testing.T) {
	p, scratch, _ := testProvisioner(t)
	// A namespace without any ServiceAccount: a claim that names a commit needs none.
	ns := kubetest.Namespace(t)
	const (
		url    = "https://git.example.test/team/project.git"
		commit = "0123456789abcdef0123456789abcdef01234567"
	)
	c := claim(ns, map[string]string{
		settings.Repository: url, settings.Commit: commit,
		settings.LFSURL: "https://lfs.example.test/team/project", settings.NoProgress: "10m",
	})
	volume, err := provision(t, p, c, class())
	if err != nil {
		t.Fatal(err)
	}
	if volume.Name != "pvc-"+string(c.UID) || volume.Namespace != "" {
		t.Errorf("volume %s/%s", volume.Namespace, volume.Name)
	}
	source := volume.Spec.CSI
	if source == nil || source.Driver != "gitlfs-csi" || source.VolumeHandle != volume.Name || source.ReadOnly || source.FSType != "" {
		t.Fatalf("source %+v", source)
	}
	want := map[string]string{
		settings.Repository: url, settings.Commit: commit,
		settings.LFSURL: "https://lfs.example.test/team/project", settings.NoProgress: "10m0s",
	}
	if !maps.Equal(source.VolumeAttributes, want) {
		t.Errorf("attributes %v, want %v", source.VolumeAttributes, want)
	}
	// The node service reads what the provisioner wrote.
	if read, err := settings.Parse(source.VolumeAttributes); err != nil || read.Commit != commit || read.NoProgress != 10*time.Minute {
		t.Errorf("the attributes read back as %+v, %v", read, err)
	}
	spec := volume.Spec
	if got := spec.Capacity[corev1.ResourceStorage]; got.Cmp(resource.MustParse("1Gi")) != 0 {
		t.Errorf("capacity %s", got.String())
	}
	if len(spec.AccessModes) != 1 || spec.AccessModes[0] != corev1.ReadOnlyMany ||
		spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimRetain || spec.StorageClassName != "repositories" ||
		len(spec.MountOptions) != 0 || spec.VolumeMode != nil {
		t.Errorf("spec %+v", spec)
	}
	empty(t, scratch)

	// A StorageClass that names no reclaim policy means Delete, and a claim's volume mode and
	// access modes are the volume's.
	filesystem := corev1.PersistentVolumeFilesystem
	c = claim(ns, map[string]string{settings.Repository: url, settings.Commit: commit})
	c.Spec.VolumeMode, c.Spec.AccessModes = &filesystem, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce, corev1.ReadOnlyMany}
	volume, err = provision(t, p, c, &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "plain"}, Provisioner: "gitlfs-csi"})
	if err != nil {
		t.Fatal(err)
	}
	if spec := volume.Spec; spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete || len(spec.AccessModes) != 2 ||
		spec.VolumeMode == nil || *spec.VolumeMode != corev1.PersistentVolumeFilesystem || spec.StorageClassName != "plain" {
		t.Errorf("spec %+v", spec)
	}
}

// A branch or a tag is looked up when the volume is made, and the volume carries the commit.
func TestProvisionLooksUpABranchOrTag(t *testing.T) {
	p, scratch, _ := testProvisioner(t)
	ns := testNamespace(t)
	for _, repo := range gittest.Repositories(t) {
		older := repo.NonTip[0]
		for name, tc := range map[string]struct {
			annotations map[string]string
			// want is the commit, or empty for the one the tag points at, which only has to be one.
			want string
		}{
			"branch":           {map[string]string{settings.Branch: "main"}, repo.Tip},
			"tag":              {map[string]string{settings.Tag: "light"}, repo.Tip},
			"tag with object":  {map[string]string{settings.Tag: "annotated"}, ""},
			"commit on branch": {map[string]string{settings.Commit: older, settings.Branch: "main"}, older},
		} {
			t.Run(repo.Name+"/"+name, func(t *testing.T) {
				tc.annotations[settings.Repository] = repo.URL
				tc.annotations[ServiceAccount] = accountWithSecret
				volume, err := provision(t, p, claim(ns, tc.annotations), class())
				if err != nil {
					t.Fatal(err)
				}
				attributes := volume.Spec.CSI.VolumeAttributes
				commit := attributes[settings.Commit]
				if len(attributes) != 2 || attributes[settings.Repository] != repo.URL || len(commit) != len(repo.Tip) {
					t.Fatalf("attributes %v, want the repository and a commit only", attributes)
				}
				if tc.want != "" && commit != tc.want {
					t.Fatalf("commit %s, want %s", commit, tc.want)
				}
				empty(t, scratch)
			})
		}
	}
}

// A claim that names no ServiceAccount uses the one called "default".
func TestProvisionUsesTheDefaultServiceAccount(t *testing.T) {
	p, _, _ := testProvisioner(t)
	ns := kubetest.Namespace(t)
	client := kubetest.Client(t).CoreV1()
	repo := gittest.Repositories(t)[0]
	server := gittest.Credentials(t)[0]
	c := claim(ns, map[string]string{settings.Repository: repo.URL, settings.Branch: "main"})

	// No ServiceAccount yet.
	if _, err := provision(t, p, c, class()); err == nil || !strings.Contains(err.Error(), ns+"/default does not exist") {
		t.Fatalf("without a ServiceAccount: %v", err)
	}
	// A ServiceAccount that links to a Secret which does not exist: the claim is told, and the
	// lookup has no credential.
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default"}, Secrets: []corev1.ObjectReference{{Name: "git-server"}}}
	if _, err := client.ServiceAccounts(ns).Create(testCtx(t), account, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := provision(t, p, c, class()); err == nil || !strings.Contains(err.Error(), "the Secrets of the ServiceAccount hold none for it") {
		t.Fatalf("with a ServiceAccount whose Secret is missing: %v", err)
	}
	found := kubetest.WaitForEvents(t, ns, "PersistentVolumeClaim", c.Name, "SecretNotFound")
	if e := found[0]; e.Type != corev1.EventTypeWarning || !strings.Contains(e.Note, "git-server") || !strings.Contains(e.Note, "default") {
		t.Fatalf("event %s %q", e.Type, e.Note)
	}
	// With the Secret there, the branch is looked up.
	_, err := client.Secrets(ns).Create(testCtx(t), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "git-server", Annotations: map[string]string{credentials.AnnotationPrefix + "0": server.URL}},
		Type:       corev1.SecretTypeBasicAuth,
		StringData: map[string]string{corev1.BasicAuthUsernameKey: server.Username, corev1.BasicAuthPasswordKey: server.Password},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	volume, err := provision(t, p, c, class())
	if err != nil || volume.Spec.CSI.VolumeAttributes[settings.Commit] != repo.Tip {
		t.Fatalf("with the Secret: %v, %v", volume, err)
	}
}

func TestProvisionRefuses(t *testing.T) {
	p, scratch, logged := testProvisioner(t)
	ns := testNamespace(t)
	repo := gittest.Repositories(t)[0]
	password := gittest.Credentials(t)[0].Password
	good := func() map[string]string {
		return map[string]string{settings.Repository: repo.URL, settings.Branch: "main", ServiceAccount: accountWithSecret}
	}
	set := func(name, value string) func(*corev1.PersistentVolumeClaim, *storagev1.StorageClass) {
		return func(c *corev1.PersistentVolumeClaim, _ *storagev1.StorageClass) {
			c.Annotations[settings.AnnotationPrefix+name] = value
		}
	}
	unset := func(name string) func(*corev1.PersistentVolumeClaim, *storagev1.StorageClass) {
		return func(c *corev1.PersistentVolumeClaim, _ *storagev1.StorageClass) {
			delete(c.Annotations, settings.AnnotationPrefix+name)
		}
	}
	block := corev1.PersistentVolumeBlock
	for _, tc := range []struct {
		name   string
		mutate func(*corev1.PersistentVolumeClaim, *storagev1.StorageClass)
		want   string
	}{
		{"no annotations of the driver", func(c *corev1.PersistentVolumeClaim, _ *storagev1.StorageClass) {
			c.Annotations = map[string]string{"example.test/owner": "team"}
		}, `"repository" is required`},
		{"no repository", unset(settings.Repository), settings.AnnotationPrefix + `: "repository" is required`},
		{"nothing to show", unset(settings.Branch), "one of commit, branch and tag"},
		{"a tag with a branch", set(settings.Tag, "light"), "a tag cannot be combined"},
		{"an annotation the driver does not know", set("revision", repo.Tip), "unknown annotations: " + settings.AnnotationPrefix + "revision"},
		{"a time that is no duration", set(settings.NoProgress, "soon"), `"no-progress-timeout": "soon" is not a duration`},
		{"a repository URL with a password", set(settings.Repository, "https://someone:planted-value@git.example.test/team/repo.git"), "user name or password"},
		{"a ServiceAccount name that is none", set(ServiceAccount, "../default"), "not a valid ServiceAccount name"},
		{"a ServiceAccount that does not exist", set(ServiceAccount, "absent"), ns + "/absent does not exist"},
		{"a ServiceAccount without a credential for the server", unset(ServiceAccount), "the Secrets of the ServiceAccount hold none for it"},
		{"a branch the repository does not have", set(settings.Branch, "no-such-branch"), "no such branch or tag: refs/heads/no-such-branch"},
		{"a tag the repository does not have", func(c *corev1.PersistentVolumeClaim, sc *storagev1.StorageClass) {
			unset(settings.Branch)(c, sc)
			set(settings.Tag, "no-such-tag")(c, sc)
		}, "no such branch or tag: refs/tags/no-such-tag"},
		{"a commit that is not on the branch", func(c *corev1.PersistentVolumeClaim, sc *storagev1.StorageClass) {
			set(settings.Commit, repo.Tip)(c, sc)
			set(settings.Branch, "moving")(c, sc)
		}, "the commit is not on the branch"},
		{"a repository the server does not have", set(settings.Repository, strings.TrimSuffix(repo.URL, ".git")+"-absent.git"), "the server has no repository at the URL"},
		{"a claim with a selector", func(c *corev1.PersistentVolumeClaim, _ *storagev1.StorageClass) {
			c.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"tier": "files"}}
		}, "selector"},
		{"a claim for a block device", func(c *corev1.PersistentVolumeClaim, _ *storagev1.StorageClass) { c.Spec.VolumeMode = &block }, "volume mode Block"},
		{"a StorageClass with mount options", func(_ *corev1.PersistentVolumeClaim, sc *storagev1.StorageClass) {
			sc.MountOptions = []string{"noatime"}
		}, "mount options"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, sc := claim(ns, good()), class()
			tc.mutate(c, sc)
			before := len(logged.String())
			volume, err := provision(t, p, c, sc)
			if err == nil || volume != nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want no volume and an error with %q, got %v, %v", tc.want, volume, err)
			}
			// The error goes into an event on the claim: no password, and nothing a server sent.
			for _, private := range []string{password, "planted-value", "remote:", "fatal:"} {
				if strings.Contains(err.Error(), private) {
					t.Fatalf("the error contains %q: %v", private, err)
				}
			}
			// The log has the claim, and never a password.
			if entry := logged.String()[before:]; !strings.Contains(entry, c.Name) || strings.Contains(entry, password) || strings.Contains(entry, "planted-value") {
				t.Fatalf("log: %s", entry)
			}
			empty(t, scratch)
		})
	}
}

func TestDeleteAndNew(t *testing.T) {
	p, scratch, _ := testProvisioner(t)
	if err := p.Delete(testCtx(t), &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pvc-1"}}); err != nil {
		t.Fatal(err)
	}
	valid := Options{DriverName: "gitlfs-csi", Git: p.git, Credentials: p.credentials, Scratch: scratch, Log: p.log, Events: p.events}
	if _, err := New(valid); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Options){
		"no driver name":     func(o *Options) { o.DriverName = "" },
		"no git":             func(o *Options) { o.Git = nil },
		"no reader":          func(o *Options) { o.Credentials = nil },
		"relative directory": func(o *Options) { o.Scratch = "lookups" },
		"no logger":          func(o *Options) { o.Log = nil },
		"no event recorder":  func(o *Options) { o.Events = nil },
	} {
		o := valid
		mutate(&o)
		if _, err := New(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Run serves the claims of the cluster: a claim whose StorageClass names the driver gets a
// volume that is bound to it, a claim with settings the driver refuses is told why, and the
// lease is given up when Run is told to stop.
func TestRun(t *testing.T) {
	p, _, _ := testProvisioner(t)
	client := kubetest.Client(t)
	ns := testNamespace(t)
	repo := gittest.Repositories(t)[0]
	if _, err := client.StorageV1().StorageClasses().Create(testCtx(t), class(), metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	// Set up here, before Run's goroutines and the claims below use a client.
	provisionController := p.Controller(ctx, client)
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, client, provisionController, ns, "test-provisioner") }()

	// create stores a claim as a user writes it, with the annotation that the cluster's own
	// volume controller adds for a claim whose StorageClass names a provisioner.
	create := func(annotations map[string]string) *corev1.PersistentVolumeClaim {
		t.Helper()
		c := claim(ns, annotations)
		c.UID = ""
		c.Annotations["volume.kubernetes.io/storage-provisioner"] = "gitlfs-csi"
		name := "repositories"
		c.Spec.StorageClassName = &name
		created, err := client.CoreV1().PersistentVolumeClaims(ns).Create(testCtx(t), c, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return created
	}
	served := create(map[string]string{settings.Repository: repo.URL, settings.Branch: "main", ServiceAccount: accountWithSecret})
	refused := create(map[string]string{settings.Repository: repo.URL})

	var volume *corev1.PersistentVolume
	deadline := time.Now().Add(time.Minute)
	for {
		var err error
		volume, err = client.CoreV1().PersistentVolumes().Get(testCtx(t), "pvc-"+string(served.UID), metav1.GetOptions{})
		if err == nil {
			break
		}
		if !apierrors.IsNotFound(err) || time.Now().After(deadline) {
			t.Fatalf("the claim's volume: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if ref := volume.Spec.ClaimRef; ref == nil || ref.Namespace != ns || ref.Name != served.Name || ref.UID != served.UID {
		t.Errorf("the volume is for %+v", volume.Spec.ClaimRef)
	}
	if got := volume.Spec.CSI.VolumeAttributes; got[settings.Commit] != repo.Tip || got[settings.Repository] != repo.URL || len(got) != 2 {
		t.Errorf("attributes %v", got)
	}
	if volume.Annotations["pv.kubernetes.io/provisioned-by"] != "gitlfs-csi" || volume.Spec.StorageClassName != "repositories" {
		t.Errorf("annotations %v, class %q", volume.Annotations, volume.Spec.StorageClassName)
	}

	// The claim that names nothing to show is told so, in the provisioner's words.
	deadline = time.Now().Add(time.Minute)
	for {
		told := false
		for _, e := range kubetest.Events(t, ns, "PersistentVolumeClaim", refused.Name) {
			told = told || (e.Reason == "ProvisioningFailed" && strings.Contains(e.Note, "one of commit, branch and tag"))
		}
		if told {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("events on the refused claim: %+v", kubetest.Events(t, ns, "PersistentVolumeClaim", refused.Name))
		}
		time.Sleep(200 * time.Millisecond)
	}
	if _, err := client.CoreV1().PersistentVolumes().Get(testCtx(t), "pvc-"+string(refused.UID), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the refused claim has a volume: %v", err)
	}

	lease, err := client.CoordinationV1().Leases(ns).Get(testCtx(t), "gitlfs-csi", metav1.GetOptions{})
	if err != nil || lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != "test-provisioner" {
		t.Fatalf("the lease while running: %+v, %v", lease, err)
	}
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run ended with %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("Run did not end")
	}
	lease, err = client.CoordinationV1().Leases(ns).Get(testCtx(t), "gitlfs-csi", metav1.GetOptions{})
	if err != nil || (lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity != "") {
		t.Fatalf("the lease after the stop: %+v, %v", lease.Spec, err)
	}
}
