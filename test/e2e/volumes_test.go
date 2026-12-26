package e2e

import (
	"context"

	"github.com/onsi/ginkgo/v2"
	"k8s.io/kubernetes/test/e2e/framework"
	admissionapi "k8s.io/pod-security-admission/api"
)

var _ = ginkgo.Describe("A volume in a pod", func() {
	f := framework.NewDefaultFramework("volume")
	f.NamespacePodSecurityLevel = admissionapi.LevelRestricted

	ginkgo.DescribeTable("has the files of a commit, those from LFS among them, cloned with the credential of the pod's ServiceAccount",
		func(ctx context.Context, repositoryVariable, commitVariable string) {
			account := withCredential(ctx, f)
			pod := create(ctx, f, testPod(account, checkManifest, inlineVolume(true, map[string]string{
				"repository": mustEnv(repositoryVariable),
				"commit":     mustEnv(commitVariable),
			})))
			succeeds(ctx, f, pod)
			eventSays(ctx, f, "Pod", pod.Name, "Cloned", "Cloned commit")
		},
		ginkgo.Entry("SHA-1", "LFSCSI_TEST_GIT_URL", "LFSCSI_TEST_COMMIT"),
		ginkgo.Entry("SHA-256", "LFSCSI_TEST_SHA256_GIT_URL", "LFSCSI_TEST_SHA256_COMMIT"),
	)

	ginkgo.DescribeTable("has the files of the commit a branch or a tag points at when the pod starts",
		func(ctx context.Context, key, nameVariable, check string) {
			account := withCredential(ctx, f)
			pod := create(ctx, f, testPod(account, check, inlineVolume(true, map[string]string{
				"repository": mustEnv("LFSCSI_TEST_GIT_URL"),
				key:          mustEnv(nameVariable),
			})))
			succeeds(ctx, f, pod)
		},
		ginkgo.Entry("a branch", "branch", "LFSCSI_TEST_BRANCH", checkManifest+" && grep -q 'The tip of main.' "+mountPath+"/README.md"),
		ginkgo.Entry("a tag that only names a commit", "tag", "LFSCSI_TEST_TAG", checkManifest+" && grep -q 'The tip of main.' "+mountPath+"/README.md"),
		// The first commit has the README only.
		ginkgo.Entry("a tag with a tag object", "tag", "LFSCSI_TEST_ANNOTATED_TAG", "test -f "+mountPath+"/README.md && test ! -e "+mountPath+"/data"),
	)

	ginkgo.It("of a public repository needs no credential", func(ctx context.Context) {
		pod := create(ctx, f, testPod("default", checkManifest, inlineVolume(true, map[string]string{
			"repository": mustEnv("LFSCSI_TEST_PUBLIC_GIT_URL"),
			"commit":     mustEnv("LFSCSI_TEST_COMMIT"),
		})))
		succeeds(ctx, f, pod)
	})

	ginkgo.It("of a private repository is refused when the pod's ServiceAccount holds no credential for it", func(ctx context.Context) {
		pod := create(ctx, f, testPod("default", checkManifest, inlineVolume(true, map[string]string{
			"repository": mustEnv("LFSCSI_TEST_GIT_URL"),
			"commit":     mustEnv("LFSCSI_TEST_COMMIT"),
		})))
		eventSays(ctx, f, "Pod", pod.Name, "CloneFailed", "the server did not accept the credential")
	})

	ginkgo.It("is refused when the pod does not say readOnly: true for it", func(ctx context.Context) {
		account := withCredential(ctx, f)
		pod := create(ctx, f, testPod(account, checkManifest, inlineVolume(false, map[string]string{
			"repository": mustEnv("LFSCSI_TEST_GIT_URL"),
			"commit":     mustEnv("LFSCSI_TEST_COMMIT"),
		})))
		// The kubelet reports what NodePublishVolume answered.
		eventSays(ctx, f, "Pod", pod.Name, "FailedMount", "the volume cannot be written to")
	})
})
