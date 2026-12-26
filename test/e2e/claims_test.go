package e2e

import (
	"context"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kubernetes/test/e2e/framework"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	e2epv "k8s.io/kubernetes/test/e2e/framework/pv"
	admissionapi "k8s.io/pod-security-admission/api"
)

// claim is a claim of the driver's StorageClass with the access mode ReadOnlyMany and the given
// annotations, each after the driver's prefix.
func claim(annotations map[string]string) *corev1.PersistentVolumeClaim {
	prefixed := map[string]string{}
	for name, value := range annotations {
		prefixed[prefix+name] = value
	}
	class := storageClass
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "repository-", Annotations: prefixed},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &class,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadOnlyMany},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
	}
}

var _ = ginkgo.Describe("A claim", func() {
	f := framework.NewDefaultFramework("claim")
	f.NamespacePodSecurityLevel = admissionapi.LevelRestricted

	ginkgo.It("gets a volume with the commit its branch points at, which pods on two nodes use at the same time", func(ctx context.Context) {
		nodes, err := e2enode.GetReadySchedulableNodes(ctx, f.ClientSet)
		framework.ExpectNoError(err)
		gomega.Expect(len(nodes.Items)).To(gomega.BeNumerically(">=", 2), "the test needs two nodes that take pods")

		account := withCredential(ctx, f)
		c, err := f.ClientSet.CoreV1().PersistentVolumeClaims(f.Namespace.Name).Create(ctx, claim(map[string]string{
			"repository":      mustEnv("LFSCSI_TEST_GIT_URL"),
			"branch":          mustEnv("LFSCSI_TEST_BRANCH"),
			"service-account": account,
		}), metav1.CreateOptions{})
		framework.ExpectNoError(err)
		framework.ExpectNoError(e2epv.WaitForPersistentVolumeClaimPhase(ctx, corev1.ClaimBound, f.ClientSet, f.Namespace.Name, c.Name,
			framework.Poll, framework.ClaimProvisionTimeout))
		c, err = f.ClientSet.CoreV1().PersistentVolumeClaims(f.Namespace.Name).Get(ctx, c.Name, metav1.GetOptions{})
		framework.ExpectNoError(err)
		volume, err := f.ClientSet.CoreV1().PersistentVolumes().Get(ctx, c.Spec.VolumeName, metav1.GetOptions{})
		framework.ExpectNoError(err)
		gomega.Expect(volume.Spec.CSI).NotTo(gomega.BeNil())
		gomega.Expect(volume.Spec.CSI.VolumeAttributes).To(gomega.Equal(map[string]string{
			"repository": mustEnv("LFSCSI_TEST_GIT_URL"),
			"commit":     mustEnv("LFSCSI_TEST_COMMIT"),
		}), "the volume carries the commit, not the branch")

		// The pods say nothing about readOnly: the claim's access mode is enough.
		var listings []string
		var pods []*corev1.Pod
		for _, node := range nodes.Items[:2] {
			pod := testPod(account, checkManifest+" && "+listFiles, claimVolume(c.Name))
			pod.Spec.NodeSelector = map[string]string{corev1.LabelHostname: node.Labels[corev1.LabelHostname]}
			pods = append(pods, create(ctx, f, pod))
		}
		for _, pod := range pods {
			listings = append(listings, succeeds(ctx, f, pod))
		}
		gomega.Expect(listings[1]).To(gomega.Equal(listings[0]), "the pods on the two nodes see the same files")
		gomega.Expect(listings[0]).To(gomega.ContainSubstring("./data/SHA256SUMS"))

		// The volume goes with its claim, by the reclaim policy Delete of the chart's class.
		for _, pod := range pods {
			framework.ExpectNoError(e2epod.DeletePodWithWait(ctx, f.ClientSet, pod))
		}
		framework.ExpectNoError(f.ClientSet.CoreV1().PersistentVolumeClaims(f.Namespace.Name).Delete(ctx, c.Name, metav1.DeleteOptions{}))
		framework.ExpectNoError(e2epv.WaitForPersistentVolumeDeleted(ctx, f.ClientSet, volume.Name, framework.Poll, framework.ClaimProvisionTimeout))
	})

	ginkgo.It("with an annotation the driver does not know gets no volume, and an event that names the annotation", func(ctx context.Context) {
		c, err := f.ClientSet.CoreV1().PersistentVolumeClaims(f.Namespace.Name).Create(ctx, claim(map[string]string{
			"repository": mustEnv("LFSCSI_TEST_GIT_URL"),
			"commit":     mustEnv("LFSCSI_TEST_COMMIT"),
			"revision":   "main",
		}), metav1.CreateOptions{})
		framework.ExpectNoError(err)
		eventSays(ctx, f, "PersistentVolumeClaim", c.Name, "ProvisioningFailed", prefix+"revision")
		c, err = f.ClientSet.CoreV1().PersistentVolumeClaims(f.Namespace.Name).Get(ctx, c.Name, metav1.GetOptions{})
		framework.ExpectNoError(err)
		gomega.Expect(c.Status.Phase).To(gomega.Equal(corev1.ClaimPending))
	})
})
