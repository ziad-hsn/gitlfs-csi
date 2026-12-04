package csi

import (
	"log/slog"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/ziad-hsn/gitlfs-csi/internal/credentials"
	"github.com/ziad-hsn/gitlfs-csi/internal/kubetest"
)

const (
	goodCommit = "0123456789abcdef0123456789abcdef01234567"
	goodURL    = "https://git.example.test/team/project.git"
)

func goodContext() map[string]string {
	return map[string]string{
		"repository":                             goodURL,
		"commit":                                 goodCommit,
		"csi.storage.k8s.io/ephemeral":           "true",
		"csi.storage.k8s.io/pod.name":            "reader-0",
		"csi.storage.k8s.io/pod.namespace":       "team",
		"csi.storage.k8s.io/pod.uid":             "0b0c1a7e-5f3c-4c4e-9d0b-1f1d9f4d2a11",
		"csi.storage.k8s.io/serviceAccount.name": "builder",
	}
}

func TestParseVolumeAttributes(t *testing.T) {
	set := func(key, value string) func(map[string]string) {
		return func(m map[string]string) { m[key] = value }
	}
	unset := func(keys ...string) func(map[string]string) {
		return func(m map[string]string) {
			for _, key := range keys {
				delete(m, key)
			}
		}
	}
	both := func(mutations ...func(map[string]string)) func(map[string]string) {
		return func(m map[string]string) {
			for _, mutate := range mutations {
				mutate(m)
			}
		}
	}
	tests := []struct {
		name    string
		mutate  func(map[string]string)
		wantErr string
	}{
		{"commit", unset(), ""},
		{"commit of a SHA-256 repository", set("commit", strings.Repeat("a", 64)), ""},
		{"branch", both(unset("commit"), set("branch", "main")), ""},
		{"branch with a slash", both(unset("commit"), set("branch", "release/1.x")), ""},
		{"tag", both(unset("commit"), set("tag", "v1.0.0")), ""},
		{"commit with its branch", set("branch", "main"), ""},
		{"LFS endpoint", set("lfs-url", "https://lfs.example.test/team/project"), ""},
		{"time without progress", set("no-progress-timeout", "10m"), ""},
		{"repository over http with a port", set("repository", "http://git.example.test:3000/team/project.git"), ""},
		{"without the pod's name and uid", unset("csi.storage.k8s.io/pod.name", "csi.storage.k8s.io/pod.uid"), ""},
		{"a PersistentVolume", both(set("csi.storage.k8s.io/ephemeral", "false"), set("storage.kubernetes.io/csiProvisionerIdentity", "1700000000000-1234-gitlfs-csi")), ""},
		{"keys of Kubernetes the driver does not read", both(set("csi.storage.k8s.io/serviceAccount.tokens", "{}"), set("csi.storage.k8s.io/other", "x")), ""},

		{"unknown key", set("url", goodURL), "unknown volume attributes: url"},
		{"the key the commit had before", set("revision", goodCommit), "unknown volume attributes: revision"},
		{"two unknown keys", both(set("ref", "main"), set("depth", "1")), "unknown volume attributes: depth, ref"},
		{"repository missing", unset("repository"), `"repository" is required`},
		{"repository empty", set("repository", ""), `"repository" is required`},
		{"repository by name", set("repository", "project"), "http:// or https://"},
		{"repository over ssh", set("repository", "ssh://git@git.example.test/team/project.git"), "http:// or https://"},
		{"repository in the short ssh form", set("repository", "git@git.example.test:team/project.git"), "repository URL"},
		{"repository as a local path", set("repository", "/srv/git/project.git"), "http:// or https://"},
		{"repository with a user name", set("repository", "https://reader@git.example.test/team/project.git"), "user name or password"},
		{"repository with a query", set("repository", goodURL+"?ref=main"), "query or a fragment"},
		{"repository that is an option", set("repository", "--upload-pack=touch /dev/shm/x"), "repository URL"},
		{"nothing to show", unset("commit"), "one of commit, branch and tag"},
		{"tag with commit", set("tag", "v1.0.0"), "a tag cannot be combined"},
		{"tag with branch", both(unset("commit"), set("tag", "v1.0.0"), set("branch", "main")), "a tag cannot be combined"},
		{"commit that is a branch name", set("commit", "main"), "not a full commit id"},
		{"commit cut short", set("commit", goodCommit[:12]), "not a full commit id"},
		{"commit in upper case", set("commit", strings.ToUpper(goodCommit)), "not a full commit id"},
		{"commit with a newline", set("commit", goodCommit+"\n"), "not a full commit id"},
		{"commit of 50 characters", set("commit", strings.Repeat("a", 50)), "not a full commit id"},
		{"branch that is an option", both(unset("commit"), set("branch", "--upload-pack=x")), "cannot start with a dash"},
		{"LFS URL over another transport", set("lfs-url", "s3://bucket/store"), "LFS URL"},
		{"time that is no duration", set("no-progress-timeout", "ten minutes"), "not a duration"},
		{"time without a unit", set("no-progress-timeout", "300"), "not a duration"},
		{"time of zero", set("no-progress-timeout", "0s"), "not more than zero"},
		{"time below zero", set("no-progress-timeout", "-5m"), "not more than zero"},
		{"time under a second", set("no-progress-timeout", "500ms"), "whole number of seconds"},
		{"time with a fraction of a second", set("no-progress-timeout", "2.5s"), "whole number of seconds"},
		{"pod namespace missing", unset("csi.storage.k8s.io/pod.namespace"), "podInfoOnMount"},
		{"pod namespace invalid", set("csi.storage.k8s.io/pod.namespace", "Bad NS"), "not a valid namespace"},
		{"ServiceAccount missing", unset("csi.storage.k8s.io/serviceAccount.name"), "podInfoOnMount"},
		{"ServiceAccount invalid", set("csi.storage.k8s.io/serviceAccount.name", "../default"), "not a valid ServiceAccount name"},
		{"pod name invalid", set("csi.storage.k8s.io/pod.name", "../x"), "not a valid pod name"},
		{"pod uid invalid", set("csi.storage.k8s.io/pod.uid", "../../x"), "not a valid uid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := goodContext()
			tt.mutate(ctx)
			got, err := parseVolumeAttributes(ctx)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("want an error with %q, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := volumeAttributes{
				Repository: ctx["repository"], Commit: ctx["commit"], Branch: ctx["branch"], Tag: ctx["tag"], LFSURL: ctx["lfs-url"],
				PodNamespace: "team", PodName: ctx["csi.storage.k8s.io/pod.name"], PodUID: ctx["csi.storage.k8s.io/pod.uid"], ServiceAccount: "builder",
			}
			if ctx["no-progress-timeout"] != "" {
				want.NoProgress = 10 * time.Minute
			}
			if got != want {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestParseVolumeAttributesNilContext(t *testing.T) {
	if _, err := parseVolumeAttributes(nil); err == nil {
		t.Fatal("a call without a volume context was accepted")
	}
}

func TestWhatNamesWhatAVolumeShows(t *testing.T) {
	for want, a := range map[string]volumeAttributes{
		"commit " + goodCommit: {Commit: goodCommit},
		"branch main":          {Branch: "main"},
		"tag v1.0.0":           {Tag: "v1.0.0"},
		"commit " + goodCommit + " of branch main": {Commit: goodCommit, Branch: "main"},
	} {
		if got := a.what(); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

// The examples are applied as they are written: the API server accepts them, the pod's volume
// is one the driver publishes, and the Secret is one the driver takes a credential from.
func TestExamples(t *testing.T) {
	read := func(path string, into any) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.UnmarshalStrict(data, into); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
	var (
		pod     corev1.Pod
		secret  corev1.Secret
		account corev1.ServiceAccount
	)
	read("../../examples/pod.yaml", &pod)
	read("../../examples/secret.yaml", &secret)
	read("../../examples/serviceaccount.yaml", &account)

	ns := kubetest.Namespace(t)
	client := kubetest.Client(t).CoreV1()
	pod.Namespace, secret.Namespace, account.Namespace = ns, ns, ns
	if _, err := client.Secrets(ns).Create(testCtx(t), &secret, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.ServiceAccounts(ns).Create(testCtx(t), &account, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	created, err := client.Pods(ns).Create(testCtx(t), &pod, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}

	if len(created.Spec.Volumes) != 1 || created.Spec.Volumes[0].CSI == nil {
		t.Fatalf("the example has no inline CSI volume: %+v", created.Spec.Volumes)
	}
	volume := created.Spec.Volumes[0].CSI
	if volume.Driver != "gitlfs-csi" || volume.FSType != nil || volume.ReadOnly == nil || !*volume.ReadOnly {
		t.Fatalf("driver %q, fsType %v, readOnly %v", volume.Driver, volume.FSType, volume.ReadOnly)
	}
	if created.Spec.ServiceAccountName != account.Name {
		t.Fatalf("the pod runs as %q, the example ServiceAccount is %q", created.Spec.ServiceAccountName, account.Name)
	}
	// What the kubelet sends for it: the pod's attributes and its own keys.
	volumeContext := map[string]string{ctxPodNS: ns, ctxPodName: created.Name, ctxPodUID: string(created.UID), ctxSAName: created.Spec.ServiceAccountName}
	maps.Copy(volumeContext, volume.VolumeAttributes)
	attrs, err := parseVolumeAttributes(volumeContext)
	if err != nil {
		t.Fatal(err)
	}

	// The credential the driver finds for the pod is for the repository of its volume.
	found, err := credentials.NewReader(kubetest.Client(t), slog.New(slog.DiscardHandler)).ForServiceAccount(testCtx(t), ns, attrs.ServiceAccount)
	if err != nil {
		t.Fatal(err)
	}
	if len(found.Credentials) != 1 || len(found.Missing) != 0 || !strings.HasPrefix(attrs.Repository, found.Credentials[0].URL+"/") {
		t.Fatalf("credentials for the example pod: %d, missing %q, repository %s", len(found.Credentials), found.Missing, attrs.Repository)
	}
}
