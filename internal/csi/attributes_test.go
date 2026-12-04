package csi

import (
	"maps"
	"os"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"github.com/ziad-hsn/gitlfs-csi/internal/repository/repositorytest"
)

const goodRev = "0123456789abcdef0123456789abcdef01234567"

func goodContext() map[string]string {
	return map[string]string{
		"repository":                             "models",
		"revision":                               goodRev,
		"csi.storage.k8s.io/ephemeral":           "true",
		"csi.storage.k8s.io/pod.name":            "model-server-0",
		"csi.storage.k8s.io/pod.namespace":       "ml",
		"csi.storage.k8s.io/pod.uid":             "0b0c1a7e-5f3c-4c4e-9d0b-1f1d9f4d2a11",
		"csi.storage.k8s.io/serviceAccount.name": "default",
	}
}

func TestParseVolumeAttributes(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(map[string]string)
		readonly bool
		wantErr  string
	}{
		{"valid", func(map[string]string) {}, true, ""},
		{"valid without optional pod keys", func(m map[string]string) {
			delete(m, "csi.storage.k8s.io/pod.name")
			delete(m, "csi.storage.k8s.io/pod.uid")
		}, true, ""},
		{"not read-only", func(map[string]string) {}, false, "read-only"},
		{"not ephemeral", func(m map[string]string) { m["csi.storage.k8s.io/ephemeral"] = "false" }, true, "inline ephemeral"},
		{"ephemeral missing", func(m map[string]string) { delete(m, "csi.storage.k8s.io/ephemeral") }, true, "inline ephemeral"},
		{"unknown key", func(m map[string]string) { m["url"] = "http://x" }, true, "unknown volume attributes: url"},
		{"unknown csi key", func(m map[string]string) { m["csi.storage.k8s.io/other"] = "x" }, true, "unknown volume attributes"},
		{"repository missing", func(m map[string]string) { delete(m, "repository") }, true, `"repository" is required`},
		{"repository empty", func(m map[string]string) { m["repository"] = "" }, true, `"repository" is required`},
		{"repository uppercase", func(m map[string]string) { m["repository"] = "AiModels" }, true, "not a valid LFSRepository name"},
		{"repository slash", func(m map[string]string) { m["repository"] = "a/b" }, true, "not a valid LFSRepository name"},
		{"repository url", func(m map[string]string) { m["repository"] = "https://host/x.git" }, true, "not a valid LFSRepository name"},
		{"repository too long", func(m map[string]string) { m["repository"] = strings.Repeat("a", 254) }, true, "not a valid LFSRepository name"},
		{"repository empty label", func(m map[string]string) { m["repository"] = "a..b" }, true, "not a valid LFSRepository name"},
		{"repository with dots", func(m map[string]string) { m["repository"] = "team.models-v2" }, true, ""},
		{"revision missing", func(m map[string]string) { delete(m, "revision") }, true, `"revision" is required`},
		{"revision branch", func(m map[string]string) { m["revision"] = "main" }, true, "not a full 40-character"},
		{"revision short", func(m map[string]string) { m["revision"] = goodRev[:12] }, true, "not a full 40-character"},
		{"revision uppercase", func(m map[string]string) { m["revision"] = strings.ToUpper(goodRev) }, true, "not a full 40-character"},
		{"revision non-hex", func(m map[string]string) { m["revision"] = strings.Repeat("g", 40) }, true, "not a full 40-character"},
		{"revision 64 hex", func(m map[string]string) { m["revision"] = strings.Repeat("a", 64) }, true, "not a full 40-character"},
		{"revision trailing newline", func(m map[string]string) { m["revision"] = goodRev + "\n" }, true, "not a full 40-character"},
		{"pod namespace missing", func(m map[string]string) { delete(m, "csi.storage.k8s.io/pod.namespace") }, true, "podInfoOnMount"},
		{"pod namespace invalid", func(m map[string]string) { m["csi.storage.k8s.io/pod.namespace"] = "Bad NS" }, true, "not a valid namespace"},
		{"pod name invalid", func(m map[string]string) { m["csi.storage.k8s.io/pod.name"] = "../x" }, true, "not a valid pod name"},
		{"pod uid invalid", func(m map[string]string) { m["csi.storage.k8s.io/pod.uid"] = "../../x" }, true, "not a valid uid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := goodContext()
			tt.mutate(ctx)
			got, err := parseVolumeAttributes(ctx, tt.readonly)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got.Repository != ctx[attrRepository] || got.Revision != goodRev || got.PodNamespace != "ml" {
					t.Fatalf("unexpected result %+v", got)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %q does not contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestParseVolumeAttributesNilContext(t *testing.T) {
	if _, err := parseVolumeAttributes(nil, true); err == nil {
		t.Fatal("nil context must be rejected")
	}
}

// The pod in the README is applied as it is written: the API server accepts it, and its volume
// is one the driver publishes.
func TestExamplePod(t *testing.T) {
	data, err := os.ReadFile("../../examples/pod.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var pod corev1.Pod
	if err := yaml.UnmarshalStrict(data, &pod); err != nil {
		t.Fatal(err)
	}
	repositorytest.Create(t, &pod)

	if len(pod.Spec.Volumes) != 1 || pod.Spec.Volumes[0].CSI == nil {
		t.Fatalf("the example has no inline CSI volume: %+v", pod.Spec.Volumes)
	}
	volume := pod.Spec.Volumes[0].CSI
	if volume.Driver != "gitlfs-csi" || volume.FSType != nil {
		t.Fatalf("driver %q, fsType %v", volume.Driver, volume.FSType)
	}
	// What the kubelet sends for it: the pod's attributes and its own keys.
	volumeContext := map[string]string{ctxEphemeral: "true", ctxPodNS: pod.Namespace, ctxPodName: pod.Name, ctxPodUID: string(pod.UID)}
	maps.Copy(volumeContext, volume.VolumeAttributes)
	attrs, err := parseVolumeAttributes(volumeContext, volume.ReadOnly != nil && *volume.ReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	if attrs.Repository != "models" || attrs.PodNamespace != "default" {
		t.Fatalf("%+v", attrs)
	}
}
