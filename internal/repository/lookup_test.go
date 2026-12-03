package repository_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ziad-hsn/gitlfs-csi/internal/repository"
	"github.com/ziad-hsn/gitlfs-csi/internal/repository/repositorytest"
)

// marker ends every password the tests store, so a test can check that no error message
// contains one.
const marker = "hunter2"

// TestMain stops the API server that the tests below start on first use.
func TestMain(m *testing.M) {
	code := m.Run()
	if err := repositorytest.Stop(); err != nil {
		fmt.Fprintln(os.Stderr, "stopping the API server:", err)
		code = 1
	}
	os.Exit(code)
}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func object(name string, spec repository.Spec) *repository.LFSRepository {
	return &repository.LFSRepository{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}
}

func secret(name string, secretType corev1.SecretType, data map[string]string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: repositorytest.Namespace, Name: name}, Type: secretType, StringData: data}
}

func TestReaderGet(t *testing.T) {
	reader := repository.NewReader(repositorytest.Client(t), repositorytest.Namespace)
	basic := corev1.SecretTypeBasicAuth
	repositorytest.Create(t, secret("git-creds", basic, map[string]string{"username": "git-user", "password": "git-" + marker}))
	repositorytest.Create(t, secret("lfs-creds", basic, map[string]string{"username": "lfs-user", "password": "lfs-" + marker}))
	repositorytest.Create(t, secret("opaque", corev1.SecretTypeOpaque, map[string]string{"username": "u", "password": "opaque-" + marker}))
	repositorytest.Create(t, secret("no-username", basic, map[string]string{"password": "nameless-" + marker}))
	repositorytest.Create(t, secret("empty-password", basic, map[string]string{"username": "u", "password": ""}))
	// A Secret of the same name in another namespace is not the driver's.
	repositorytest.Create(t, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "elsewhere"}, Type: basic,
		StringData: map[string]string{"username": "u", "password": "elsewhere-" + marker},
	})

	git := func(secretName string) repository.Git {
		g := repository.Git{URL: "https://git.example.test/team/models.git"}
		if secretName != "" {
			g.CredentialsSecretRef = &repository.SecretRef{Name: secretName}
		}
		return g
	}
	repositorytest.Create(t, object("anonymous", repository.Spec{Git: git(""), AllowedNamespaces: []string{"ml"}}))
	repositorytest.Create(t, object("both", repository.Spec{
		Git:               git("git-creds"),
		LFS:               &repository.LFS{URL: "https://lfs.example.test/models", CredentialsSecretRef: &repository.SecretRef{Name: "lfs-creds"}},
		AllowedNamespaces: []string{"ml", "batch"},
	}))
	repositorytest.Create(t, object("lfs-credentials-only", repository.Spec{Git: git(""), LFS: &repository.LFS{CredentialsSecretRef: &repository.SecretRef{Name: "lfs-creds"}}, AllowedNamespaces: []string{"ml"}}))
	for _, name := range []string{"absent", "opaque", "no-username", "empty-password", "elsewhere"} {
		repositorytest.Create(t, object("secret-"+name, repository.Spec{Git: git(name), AllowedNamespaces: []string{"ml"}}))
	}
	repositorytest.Create(t, object("lfs-secret-absent", repository.Spec{Git: git("git-creds"), LFS: &repository.LFS{CredentialsSecretRef: &repository.SecretRef{Name: "absent"}}, AllowedNamespaces: []string{"ml"}}))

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
		if !errors.Is(err, repository.ErrNotFound) || !strings.Contains(err.Error(), "no-such-repository") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("API server does not answer", func(t *testing.T) {
		gone, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := reader.Get(gone, "both")
		if !errors.Is(err, repository.ErrUnavailable) || errors.Is(err, repository.ErrNotFound) || errors.Is(err, repository.ErrMisconfigured) {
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
			if !errors.Is(err, repository.ErrMisconfigured) || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), name) {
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
	c := repositorytest.Client(t)
	valid := func() repository.Spec {
		return repository.Spec{
			Git:               repository.Git{URL: "https://git.example.test/team/models.git", CredentialsSecretRef: &repository.SecretRef{Name: "git-creds"}},
			LFS:               &repository.LFS{URL: "https://lfs.example.test/models", CredentialsSecretRef: &repository.SecretRef{Name: "lfs-creds"}},
			AllowedNamespaces: []string{"ml"},
		}
	}
	repositorytest.Create(t, object("valid", valid()))

	tests := []struct {
		name   string
		mutate func(*repository.Spec)
		want   string
	}{
		{"git url missing", func(s *repository.Spec) { s.Git.URL = "" }, "url scheme must be http or https"},
		{"git url over ssh", func(s *repository.Spec) { s.Git.URL = "ssh://git@git.example.test/team/models.git" }, "url scheme must be http or https"},
		{"git url with userinfo", func(s *repository.Spec) { s.Git.URL = "https://user:hunter2@git.example.test/team/models.git" }, "must not contain userinfo"},
		{"git url without host", func(s *repository.Spec) { s.Git.URL = "https:///models.git" }, "url must have a host"},
		{"git url with query", func(s *repository.Spec) { s.Git.URL = "https://git.example.test/team/models.git?x=1" }, "must not contain a query or fragment"},
		{"git url with fragment", func(s *repository.Spec) { s.Git.URL = "https://git.example.test/team/models.git#main" }, "must not contain a query or fragment"},
		{"git url too long", func(s *repository.Spec) { s.Git.URL = "https://git.example.test/" + strings.Repeat("a", 2048) }, "spec.git.url"},
		{"lfs url over ftp", func(s *repository.Spec) { s.LFS.URL = "ftp://lfs.example.test/models" }, "url scheme must be http or https"},
		{"lfs url with query", func(s *repository.Spec) { s.LFS.URL = "https://lfs.example.test/models?x=1" }, "must not contain a query or fragment"},
		{"secret name empty", func(s *repository.Spec) { s.Git.CredentialsSecretRef.Name = "" }, "spec.git.credentialsSecretRef.name"},
		{"secret name upper case", func(s *repository.Spec) { s.LFS.CredentialsSecretRef.Name = "Creds" }, "spec.lfs.credentialsSecretRef.name"},
		{"secret name with an empty label", func(s *repository.Spec) { s.Git.CredentialsSecretRef.Name = "a..b" }, "spec.git.credentialsSecretRef.name"},
		{"no namespaces", func(s *repository.Spec) { s.AllowedNamespaces = []string{} }, "spec.allowedNamespaces"},
		{"namespace wildcard", func(s *repository.Spec) { s.AllowedNamespaces = []string{"*"} }, "spec.allowedNamespaces"},
		{"namespace upper case", func(s *repository.Spec) { s.AllowedNamespaces = []string{"ML"} }, "spec.allowedNamespaces"},
		{"namespace listed twice", func(s *repository.Spec) { s.AllowedNamespaces = []string{"ml", "ml"} }, "spec.allowedNamespaces"},
		{"namespace too long", func(s *repository.Spec) { s.AllowedNamespaces = []string{strings.Repeat("a", 64)} }, "spec.allowedNamespaces"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := valid()
			tt.mutate(&spec)
			obj := object(fmt.Sprintf("invalid-%d", i), spec)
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
