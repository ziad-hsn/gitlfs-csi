package e2e

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"time"

	"github.com/onsi/ginkgo/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/kubernetes/test/e2e/framework"
	e2eevents "k8s.io/kubernetes/test/e2e/framework/events"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	imageutils "k8s.io/kubernetes/test/utils/image"
	"k8s.io/utils/ptr"
)

// The names the driver takes, as a user writes them.
const (
	driverName   = "gitlfs-csi"
	storageClass = "gitlfs-csi"
	prefix       = "gitlfs-csi.ziad-hsn.github.io/"
)

// mountPath is where a test pod has the volume.
const mountPath = "/repository"

// cloneTimeout is how long a test waits for a pod whose volume is cloned first.
const cloneTimeout = 5 * time.Minute

// The commands a test pod runs on its volume.
const (
	// checkManifest checks every file the manifest of the commit names, those from LFS among
	// them, and that the tree has no .git and keeps the executable bit.
	checkManifest = "cd " + mountPath + "/data && sha256sum -c SHA256SUMS && test -x run.sh && test ! -e " + mountPath + "/.git"
	// listFiles prints the checksum of every regular file of the tree, in a fixed order.
	listFiles = "cd " + mountPath + " && find . -type f | sort | xargs sha256sum"
)

func mustEnv(name string) string {
	ginkgo.GinkgoHelper()
	value := os.Getenv(name)
	if value == "" {
		ginkgo.Fail(fmt.Sprintf("environment variable %s is required: load the file make e2e-servers writes", name))
	}
	return value
}

// serverOf returns the scheme and host of a repository's URL.
func serverOf(repository string) string {
	ginkgo.GinkgoHelper()
	u, err := url.Parse(repository)
	framework.ExpectNoError(err)
	return u.Scheme + "://" + u.Host
}

// withCredential creates a ServiceAccount that lists a Secret with the test server's credential,
// in the namespace of f, and returns its name.
func withCredential(ctx context.Context, f *framework.Framework) string {
	ginkgo.GinkgoHelper()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "git-server",
			Annotations: map[string]string{prefix + "git-0": serverOf(mustEnv("LFSCSI_TEST_GIT_URL"))},
		},
		Type: corev1.SecretTypeBasicAuth,
		StringData: map[string]string{
			corev1.BasicAuthUsernameKey: mustEnv("LFSCSI_TEST_GIT_USERNAME"),
			corev1.BasicAuthPasswordKey: mustEnv("LFSCSI_TEST_GIT_PASSWORD"),
		},
	}
	_, err := f.ClientSet.CoreV1().Secrets(f.Namespace.Name).Create(ctx, secret, metav1.CreateOptions{})
	framework.ExpectNoError(err)
	account := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: "git-reader"},
		Secrets:    []corev1.ObjectReference{{Name: secret.Name}},
	}
	_, err = f.ClientSet.CoreV1().ServiceAccounts(f.Namespace.Name).Create(ctx, account, metav1.CreateOptions{})
	framework.ExpectNoError(err)
	return account.Name
}

// inlineVolume is a volume written into the pod, with the given settings.
func inlineVolume(readOnly bool, settings map[string]string) corev1.Volume {
	return corev1.Volume{Name: "repository", VolumeSource: corev1.VolumeSource{
		CSI: &corev1.CSIVolumeSource{Driver: driverName, ReadOnly: ptr.To(readOnly), VolumeAttributes: settings},
	}}
}

// claimVolume is the volume of a claim.
func claimVolume(claim string) corev1.Volume {
	return corev1.Volume{Name: "repository", VolumeSource: corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
	}}
}

// testPod is a pod that runs command once, as account, with volume at mountPath.
func testPod(account, command string, volume corev1.Volume) *corev1.Pod {
	ginkgo.GinkgoHelper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "reader-"},
		Spec: corev1.PodSpec{
			ServiceAccountName: account,
			RestartPolicy:      corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:         "reader",
				Image:        imageutils.GetE2EImage(imageutils.BusyBox),
				Command:      []string{"/bin/sh", "-c", command},
				VolumeMounts: []corev1.VolumeMount{{Name: volume.Name, MountPath: mountPath}},
			}},
			Volumes: []corev1.Volume{volume},
		},
	}
	framework.ExpectNoError(e2epod.MixinRestrictedPodSecurity(pod))
	return pod
}

// create creates a pod in the namespace of f and returns it as stored.
func create(ctx context.Context, f *framework.Framework, pod *corev1.Pod) *corev1.Pod {
	ginkgo.GinkgoHelper()
	created, err := f.ClientSet.CoreV1().Pods(f.Namespace.Name).Create(ctx, pod, metav1.CreateOptions{})
	framework.ExpectNoError(err)
	return created
}

// succeeds waits until a pod has ended without an error and returns what it printed.
func succeeds(ctx context.Context, f *framework.Framework, pod *corev1.Pod) string {
	ginkgo.GinkgoHelper()
	err := e2epod.WaitForPodSuccessInNamespaceTimeout(ctx, f.ClientSet, pod.Name, f.Namespace.Name, cloneTimeout)
	logs, logErr := e2epod.GetPodLogs(ctx, f.ClientSet, f.Namespace.Name, pod.Name, pod.Spec.Containers[0].Name)
	framework.ExpectNoError(err, "pod %s; it printed: %s", pod.Name, logs)
	framework.ExpectNoError(logErr)
	return logs
}

// eventSays waits for an event with reason on an object of the namespace of f whose message has
// text in it.
func eventSays(ctx context.Context, f *framework.Framework, kind, name, reason, text string) {
	ginkgo.GinkgoHelper()
	selector := fields.Set{
		"involvedObject.kind": kind,
		"involvedObject.name": name,
		"reason":              reason,
	}.AsSelector().String()
	err := e2eevents.WaitTimeoutForEvent(ctx, f.ClientSet, f.Namespace.Name, selector, text, cloneTimeout)
	framework.ExpectNoError(err, "no %s event on %s %s that says %q", reason, kind, name, text)
}
