package credentials

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/ziad-hsn/gitlfs-csi/internal/askpass"
	"github.com/ziad-hsn/gitlfs-csi/internal/git"
	"github.com/ziad-hsn/gitlfs-csi/internal/git/gittest"
	"github.com/ziad-hsn/gitlfs-csi/internal/kubetest"
)

func TestMain(m *testing.M) {
	gittest.Askpass()
	code := m.Run()
	if err := kubetest.Stop(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func reader(t *testing.T) *Reader {
	t.Helper()
	return NewReader(kubetest.Client(t), slog.New(slog.DiscardHandler))
}

// basicAuth returns a Secret of type kubernetes.io/basic-auth with one annotation for each URL.
func basicAuth(name, username, password string, urls ...string) *corev1.Secret {
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{}},
		Type:       corev1.SecretTypeBasicAuth,
		StringData: map[string]string{corev1.BasicAuthUsernameKey: username, corev1.BasicAuthPasswordKey: password},
	}
	for i, u := range urls {
		s.Annotations[AnnotationPrefix+strconv.Itoa(i)] = u
	}
	return s
}

func create(t *testing.T, namespace string, secrets ...*corev1.Secret) {
	t.Helper()
	for _, s := range secrets {
		if _, err := kubetest.Client(t).CoreV1().Secrets(namespace).Create(testCtx(t), s, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
}

// account creates a ServiceAccount that links to the named Secrets.
func account(t *testing.T, namespace, name string, secrets ...string) {
	t.Helper()
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name}}
	for _, s := range secrets {
		sa.Secrets = append(sa.Secrets, corev1.ObjectReference{Name: s})
	}
	if _, err := kubetest.Client(t).CoreV1().ServiceAccounts(namespace).Create(testCtx(t), sa, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestCredentialsOfLinkedSecrets(t *testing.T) {
	ns := kubetest.Namespace(t)
	anotherType := basicAuth("another-type", "someone", "another-type-token", "https://other.example.test")
	anotherType.Type = corev1.SecretTypeOpaque
	create(t, ns,
		basicAuth("server", "reader", "server-token", "https://git.example.test"),
		basicAuth("repository", "deploy", "repository-token", "https://git.example.test/team/repo.git", "https://LFS.example.test:443/store/"),
		basicAuth("without-annotation", "someone", "unannotated-token"),
		basicAuth("not-linked", "someone", "not-linked-token", "https://elsewhere.example.test"),
		anotherType,
	)
	account(t, ns, "builder", "repository", "server", "repository", "without-annotation", "another-type", "absent")

	var logged bytes.Buffer
	r := NewReader(kubetest.Client(t), slog.New(slog.NewTextHandler(&logged, nil)))
	found, err := r.ForServiceAccount(testCtx(t), ns, "builder")
	if err != nil {
		t.Fatal(err)
	}
	want := []askpass.Credential{
		{URL: "https://git.example.test/team/repo.git", Username: "deploy", Password: "repository-token"},
		{URL: "https://lfs.example.test/store", Username: "deploy", Password: "repository-token"},
		{URL: "https://git.example.test", Username: "reader", Password: "server-token"},
	}
	if !slices.Equal(found.Credentials, want) {
		t.Errorf("credentials: got %d, want the three of the linked, annotated basic-auth Secrets", len(found.Credentials))
		for _, c := range found.Credentials {
			t.Logf("  %s as %s", c.URL, c.Username)
		}
	}
	if !slices.Equal(found.Missing, []string{"absent"}) {
		t.Errorf("missing: %q", found.Missing)
	}
	if log := logged.String(); !strings.Contains(log, "secret=another-type") || strings.Contains(log, "token") {
		t.Errorf("log: %q", log)
	}

	// A ServiceAccount that links to nothing has no credentials.
	account(t, ns, "plain")
	if found, err := r.ForServiceAccount(testCtx(t), ns, "plain"); err != nil || len(found.Credentials) != 0 || len(found.Missing) != 0 {
		t.Errorf("a ServiceAccount without Secrets: %+v, %v", found, err)
	}
}

// A ServiceAccount reaches the Secrets of its own namespace only.
func TestSecretsOfAnotherNamespaceAreNotUsed(t *testing.T) {
	ns, other := kubetest.Namespace(t), kubetest.Namespace(t)
	create(t, other, basicAuth("shared", "reader", "the-token", "https://git.example.test"))
	account(t, ns, "builder", "shared")
	found, err := reader(t).ForServiceAccount(testCtx(t), ns, "builder")
	if err != nil {
		t.Fatal(err)
	}
	if len(found.Credentials) != 0 || !slices.Equal(found.Missing, []string{"shared"}) {
		t.Fatalf("got %d credentials, missing %q", len(found.Credentials), found.Missing)
	}
}

func TestAChangedSecretIsReadAgain(t *testing.T) {
	ns := kubetest.Namespace(t)
	create(t, ns, basicAuth("server", "reader", "first-token", "https://git.example.test"))
	account(t, ns, "builder", "server")
	r := reader(t)
	password := func() string {
		t.Helper()
		found, err := r.ForServiceAccount(testCtx(t), ns, "builder")
		if err != nil || len(found.Credentials) != 1 {
			t.Fatalf("%+v, %v", found, err)
		}
		return found.Credentials[0].Password
	}
	if got := password(); got != "first-token" {
		t.Fatalf("before the change: %q", got)
	}
	secrets := kubetest.Client(t).CoreV1().Secrets(ns)
	if _, err := secrets.Update(testCtx(t), basicAuth("server", "reader", "second-token", "https://git.example.test"), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := password(); got != "second-token" {
		t.Fatalf("after the change: %q", got)
	}
}

func TestWhatCannotBeUsed(t *testing.T) {
	only := func(name, key, value string, urls ...string) *corev1.Secret {
		s := basicAuth(name, "", "", urls...)
		s.StringData = map[string]string{key: value}
		return s
	}
	for _, tc := range []struct {
		name    string
		secrets []*corev1.Secret
		// wantInError are parts the error has to have: the objects and keys to look at.
		wantInError []string
	}{
		{
			"an annotation with a user name and a password in the URL",
			[]*corev1.Secret{basicAuth("server", "reader", "the-token", "https://reader:planted-value@git.example.test")},
			[]string{"Secret", "/server", AnnotationPrefix + "0"},
		},
		{
			"an annotation for another transport",
			[]*corev1.Secret{basicAuth("server", "reader", "the-token", "https://git.example.test", "ssh://git.example.test/team/repo.git")},
			[]string{"/server", AnnotationPrefix + "1", "http"},
		},
		{
			"an annotation that is not a URL",
			[]*corev1.Secret{basicAuth("server", "reader", "the-token", "git.example.test")},
			[]string{"/server", AnnotationPrefix + "0"},
		},
		{
			"a Secret without a password",
			[]*corev1.Secret{only("server", corev1.BasicAuthUsernameKey, "reader", "https://git.example.test")},
			[]string{"/server", `"username"`, `"password"`},
		},
		{
			"a Secret without a user name",
			[]*corev1.Secret{only("server", corev1.BasicAuthPasswordKey, "the-token", "https://git.example.test")},
			[]string{"/server", `"username"`, `"password"`},
		},
		{
			"two Secrets for one URL",
			[]*corev1.Secret{
				basicAuth("first", "reader", "first-token", "https://git.example.test/team"),
				basicAuth("second", "deploy", "second-token", "https://GIT.example.test:443/team/"),
			},
			[]string{"https://git.example.test/team", "Secret first", "Secret second", AnnotationPrefix + "0"},
		},
		{
			"one Secret with two annotations for one URL",
			[]*corev1.Secret{basicAuth("server", "reader", "the-token", "https://git.example.test", "https://git.example.test/")},
			[]string{"https://git.example.test", AnnotationPrefix + "0", AnnotationPrefix + "1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := kubetest.Namespace(t)
			create(t, ns, tc.secrets...)
			var names []string
			for _, s := range tc.secrets {
				names = append(names, s.Name)
			}
			account(t, ns, "builder", names...)
			found, err := reader(t).ForServiceAccount(testCtx(t), ns, "builder")
			if !errors.Is(err, ErrMisconfigured) {
				t.Fatalf("want ErrMisconfigured, got %+v, %v", found, err)
			}
			for _, part := range tc.wantInError {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("the error lacks %q: %v", part, err)
				}
			}
			if strings.Contains(err.Error(), "token") || strings.Contains(err.Error(), "planted-value") {
				t.Errorf("the error holds a value: %v", err)
			}
		})
	}
	t.Run("a ServiceAccount that does not exist", func(t *testing.T) {
		ns := kubetest.Namespace(t)
		_, err := reader(t).ForServiceAccount(testCtx(t), ns, "absent")
		if !errors.Is(err, ErrMisconfigured) || !strings.Contains(err.Error(), ns+"/absent") {
			t.Fatalf("got %v", err)
		}
	})
}

func TestAnAPIServerThatDoesNotAnswer(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := l.Addr().String()
	l.Close()
	client, err := kubernetes.NewForConfig(&rest.Config{Host: "http://" + address, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	_, err = NewReader(client, slog.New(slog.DiscardHandler)).ForServiceAccount(testCtx(t), "default", "builder")
	if !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrMisconfigured) {
		t.Fatalf("want ErrUnavailable, got %v", err)
	}
}

// What the reader finds for a ServiceAccount is what git needs for a private repository.
func TestCloneWithTheCredentialsOfAServiceAccount(t *testing.T) {
	repo := gittest.Repositories(t)[0]
	server := gittest.Credentials(t)[0]
	ns := kubetest.Namespace(t)
	create(t, ns, basicAuth("git-server", server.Username, server.Password, server.URL))
	account(t, ns, "with-secret", "git-server")
	account(t, ns, "without-secret")
	runner := gittest.Runner(t, 0)
	clone := func(serviceAccount string) (string, error) {
		t.Helper()
		found, err := reader(t).ForServiceAccount(testCtx(t), ns, serviceAccount)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		tree := filepath.Join(dir, "tree")
		_, err = runner.Clone(testCtx(t), git.Request{
			URL: repo.URL, Commit: repo.Tip, Tree: tree, Scratch: filepath.Join(dir, "scratch"), Credentials: found.Credentials,
		})
		return tree, err
	}
	tree, err := clone("with-secret")
	if err != nil {
		t.Fatal(err)
	}
	// A file that is stored in LFS: git-lfs was given the credential too.
	if info, err := os.Stat(filepath.Join(tree, "data", "large-1024.bin")); err != nil || info.Size() != 1024 {
		t.Fatalf("the file from LFS: %v, %v", info, err)
	}
	_, err = clone("without-secret")
	if ge, ok := errors.AsType[*git.Error](err); !ok || ge.Reason() != git.ReasonCredential {
		t.Fatalf("want a clone refused for its credential, got %v", err)
	}
}
