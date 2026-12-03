package repository

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const (
	// driverNamespace is where the tests keep the credential Secrets.
	driverNamespace = "driver"
	// marker ends every password the tests store, so a test can check that no error message
	// contains one.
	marker = "hunter2"
)

var (
	apiServerOnce sync.Once
	apiServer     *envtest.Environment
	apiClient     client.Client
	errAPIServer  error
)

// TestMain stops the API server that the tests below start on first use.
func TestMain(m *testing.M) {
	code := m.Run()
	if apiServer != nil {
		if err := apiServer.Stop(); err != nil {
			fmt.Fprintln(os.Stderr, "stopping the API server:", err)
			code = 1
		}
	}
	os.Exit(code)
}

// testClient returns a client for a real API server with the LFSRepository CRD installed. The
// server is started once per test run from the binaries in KUBEBUILDER_ASSETS; a missing
// variable is a failure, not a skip.
func testClient(t *testing.T) client.Client {
	t.Helper()
	apiServerOnce.Do(func() {
		if os.Getenv("KUBEBUILDER_ASSETS") == "" {
			errAPIServer = errors.New("environment variable KUBEBUILDER_ASSETS is required (tests use a real API server; see the README)")
			return
		}
		env := &envtest.Environment{CRDDirectoryPaths: []string{"../../deploy/crd"}, ErrorIfCRDPathMissing: true}
		config, err := env.Start()
		if err != nil {
			errAPIServer = err
			return
		}
		apiServer = env
		scheme := runtime.NewScheme()
		if err := errors.Join(clientgoscheme.AddToScheme(scheme), AddToScheme(scheme)); err != nil {
			errAPIServer = err
			return
		}
		if apiClient, err = client.New(config, client.Options{Scheme: scheme}); err != nil {
			errAPIServer = err
			return
		}
		errAPIServer = apiClient.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: driverNamespace}})
	})
	if errAPIServer != nil {
		t.Fatal(errAPIServer)
	}
	return apiClient
}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// create stores an object and removes it when the test ends.
func create(t *testing.T, c client.Client, obj client.Object) {
	t.Helper()
	if err := c.Create(testCtx(t), obj); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Delete(context.Background(), obj); err != nil {
			t.Error(err)
		}
	})
}

func repository(name string, spec Spec) *LFSRepository {
	return &LFSRepository{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}
}

func secret(name string, secretType corev1.SecretType, data map[string]string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: driverNamespace, Name: name}, Type: secretType, StringData: data}
}

func TestReaderGet(t *testing.T) {
	c := testClient(t)
	reader := NewReader(c, driverNamespace)
	basic := corev1.SecretTypeBasicAuth
	create(t, c, secret("git-creds", basic, map[string]string{"username": "git-user", "password": "git-" + marker}))
	create(t, c, secret("lfs-creds", basic, map[string]string{"username": "lfs-user", "password": "lfs-" + marker}))
	create(t, c, secret("opaque", corev1.SecretTypeOpaque, map[string]string{"username": "u", "password": "opaque-" + marker}))
	create(t, c, secret("no-username", basic, map[string]string{"password": "nameless-" + marker}))
	create(t, c, secret("empty-password", basic, map[string]string{"username": "u", "password": ""}))
	// A Secret of the same name in another namespace is not the driver's.
	create(t, c, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "elsewhere"}, Type: basic,
		StringData: map[string]string{"username": "u", "password": "elsewhere-" + marker},
	})

	git := func(secretName string) Git {
		g := Git{URL: "https://git.example.test/team/models.git"}
		if secretName != "" {
			g.CredentialsSecretRef = &SecretRef{Name: secretName}
		}
		return g
	}
	create(t, c, repository("anonymous", Spec{Git: git(""), AllowedNamespaces: []string{"ml"}}))
	create(t, c, repository("both", Spec{
		Git:               git("git-creds"),
		LFS:               &LFS{URL: "https://lfs.example.test/models", CredentialsSecretRef: &SecretRef{Name: "lfs-creds"}},
		AllowedNamespaces: []string{"ml", "batch"},
	}))
	create(t, c, repository("lfs-credentials-only", Spec{Git: git(""), LFS: &LFS{CredentialsSecretRef: &SecretRef{Name: "lfs-creds"}}, AllowedNamespaces: []string{"ml"}}))
	for _, name := range []string{"absent", "opaque", "no-username", "empty-password", "elsewhere"} {
		create(t, c, repository("secret-"+name, Spec{Git: git(name), AllowedNamespaces: []string{"ml"}}))
	}
	create(t, c, repository("lfs-secret-absent", Spec{Git: git("git-creds"), LFS: &LFS{CredentialsSecretRef: &SecretRef{Name: "absent"}}, AllowedNamespaces: []string{"ml"}}))

	t.Run("anonymous", func(t *testing.T) {
		got, err := reader.Get(testCtx(t), "anonymous")
		if err != nil {
			t.Fatal(err)
		}
		if !got.GitCredentials.IsZero() || !got.LFSCredentials.IsZero() || got.Spec.Git.URL != "https://git.example.test/team/models.git" || !got.Spec.AllowsNamespace("ml") {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("credentials for both servers", func(t *testing.T) {
		got, err := reader.Get(testCtx(t), "both")
		if err != nil {
			t.Fatal(err)
		}
		if got.GitCredentials.Username != "git-user" || got.GitCredentials.Password != "git-"+marker || got.LFSCredentials.Username != "lfs-user" || got.LFSCredentials.Password != "lfs-"+marker {
			t.Fatal("the credentials are not those of the two Secrets")
		}
		if got.Spec.LFS.URL != "https://lfs.example.test/models" || !got.Spec.AllowsNamespace("batch") || got.Spec.AllowsNamespace("other") {
			t.Fatalf("%+v", got.Spec)
		}
	})
	t.Run("credentials for the LFS server only", func(t *testing.T) {
		got, err := reader.Get(testCtx(t), "lfs-credentials-only")
		if err != nil || !got.GitCredentials.IsZero() || got.LFSCredentials.Username != "lfs-user" {
			t.Fatalf("%v, %v", got, err)
		}
	})
	t.Run("repository does not exist", func(t *testing.T) {
		_, err := reader.Get(testCtx(t), "no-such-repository")
		if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "no-such-repository") {
			t.Fatalf("got %v", err)
		}
	})

	misconfigured := map[string]string{
		"secret-absent":         "Secret driver/absent does not exist",
		"secret-opaque":         `has type "Opaque"`,
		"secret-no-username":    `needs the keys "username" and "password"`,
		"secret-empty-password": `needs the keys "username" and "password"`,
		"secret-elsewhere":      "Secret driver/elsewhere does not exist",
		"lfs-secret-absent":     "spec.lfs.credentialsSecretRef: the Secret driver/absent does not exist",
	}
	for name, want := range misconfigured {
		t.Run(name, func(t *testing.T) {
			_, err := reader.Get(testCtx(t), name)
			if !errors.Is(err, ErrMisconfigured) || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), name) {
				t.Fatalf("got %v", err)
			}
			if strings.Contains(err.Error(), marker) {
				t.Fatalf("the error contains a secret value: %v", err)
			}
		})
	}
}

// The API server refuses an LFSRepository that breaks a rule of the CRD.
func TestCRDRejectsInvalidObjects(t *testing.T) {
	c := testClient(t)
	valid := func() Spec {
		return Spec{
			Git:               Git{URL: "https://git.example.test/team/models.git", CredentialsSecretRef: &SecretRef{Name: "git-creds"}},
			LFS:               &LFS{URL: "https://lfs.example.test/models", CredentialsSecretRef: &SecretRef{Name: "lfs-creds"}},
			AllowedNamespaces: []string{"ml"},
		}
	}
	create(t, c, repository("valid", valid()))

	tests := []struct {
		name   string
		mutate func(*Spec)
		want   string
	}{
		{"git url missing", func(s *Spec) { s.Git.URL = "" }, "url scheme must be http or https"},
		{"git url over ssh", func(s *Spec) { s.Git.URL = "ssh://git@git.example.test/team/models.git" }, "url scheme must be http or https"},
		{"git url with userinfo", func(s *Spec) { s.Git.URL = "https://user:hunter2@git.example.test/team/models.git" }, "must not contain userinfo"},
		{"git url without host", func(s *Spec) { s.Git.URL = "https:///models.git" }, "url must have a host"},
		{"git url with query", func(s *Spec) { s.Git.URL = "https://git.example.test/team/models.git?x=1" }, "must not contain a query or fragment"},
		{"git url with fragment", func(s *Spec) { s.Git.URL = "https://git.example.test/team/models.git#main" }, "must not contain a query or fragment"},
		{"git url too long", func(s *Spec) { s.Git.URL = "https://git.example.test/" + strings.Repeat("a", 2048) }, "spec.git.url"},
		{"lfs url over ftp", func(s *Spec) { s.LFS.URL = "ftp://lfs.example.test/models" }, "url scheme must be http or https"},
		{"lfs url with query", func(s *Spec) { s.LFS.URL = "https://lfs.example.test/models?x=1" }, "must not contain a query or fragment"},
		{"secret name empty", func(s *Spec) { s.Git.CredentialsSecretRef.Name = "" }, "spec.git.credentialsSecretRef.name"},
		{"secret name upper case", func(s *Spec) { s.LFS.CredentialsSecretRef.Name = "Creds" }, "spec.lfs.credentialsSecretRef.name"},
		{"secret name with an empty label", func(s *Spec) { s.Git.CredentialsSecretRef.Name = "a..b" }, "spec.git.credentialsSecretRef.name"},
		{"no namespaces", func(s *Spec) { s.AllowedNamespaces = []string{} }, "spec.allowedNamespaces"},
		{"namespace wildcard", func(s *Spec) { s.AllowedNamespaces = []string{"*"} }, "spec.allowedNamespaces"},
		{"namespace upper case", func(s *Spec) { s.AllowedNamespaces = []string{"ML"} }, "spec.allowedNamespaces"},
		{"namespace listed twice", func(s *Spec) { s.AllowedNamespaces = []string{"ml", "ml"} }, "spec.allowedNamespaces"},
		{"namespace too long", func(s *Spec) { s.AllowedNamespaces = []string{strings.Repeat("a", 64)} }, "spec.allowedNamespaces"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := valid()
			tt.mutate(&spec)
			obj := repository(fmt.Sprintf("invalid-%d", i), spec)
			err := c.Create(testCtx(t), obj)
			if err == nil {
				if err := c.Delete(testCtx(t), obj); err != nil {
					t.Error(err)
				}
				t.Fatal("the API server accepted the object")
			}
			if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("want an Invalid error mentioning %q, got %v", tt.want, err)
			}
			// What the API server refuses, the Go validation refuses too.
			if spec.Validate() == nil {
				t.Error("Spec.Validate accepts what the CRD refuses")
			}
		})
	}
}
