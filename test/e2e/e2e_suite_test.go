// Package e2e holds the cluster tests of gitlfs-csi: the driver, installed from the chart, gives
// pods and claims the files of commits of the Git server that test/servers/start-in-cluster.sh
// runs in the same cluster.
//
// Run them with "make e2e" after "make e2e-servers" and ". bin/e2e-servers.env", against a
// cluster of more than one node whose nodes hold the image named by LFSCSI_TEST_IMAGE.
package e2e

import (
	"flag"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"k8s.io/kubernetes/test/e2e/framework"
	"k8s.io/kubernetes/test/e2e/framework/config"
)

// The chart's release and namespace for the tests.
const (
	release   = "gitlfs-csi"
	namespace = "gitlfs-csi"
)

func TestMain(m *testing.M) {
	config.CopyFlags(config.Flags, flag.CommandLine)
	framework.RegisterCommonFlags(flag.CommandLine)
	framework.RegisterClusterFlags(flag.CommandLine)
	flag.Parse()
	framework.AfterReadingAllFlags(&framework.TestContext)
	os.Exit(m.Run())
}

func TestE2E(t *testing.T) {
	gomega.RegisterFailHandler(ginkgo.Fail)
	ginkgo.RunSpecs(t, "gitlfs-csi cluster tests")
}

// run runs a command from the root of the repository, with its output in the test's.
func run(name string, args ...string) {
	ginkgo.GinkgoHelper()
	framework.Logf("running %s %s", name, strings.Join(args, " "))
	cmd := exec.Command(name, args...)
	cmd.Dir = "../.."
	cmd.Stdout = ginkgo.GinkgoWriter
	cmd.Stderr = ginkgo.GinkgoWriter
	framework.ExpectNoError(cmd.Run(), "%s %s", name, strings.Join(args, " "))
}

var _ = ginkgo.BeforeSuite(func() {
	image := mustEnv("LFSCSI_TEST_IMAGE")
	colon := strings.LastIndex(image, ":")
	gomega.Expect(colon > 0 && !strings.Contains(image[colon:], "/")).To(gomega.BeTrueBecause("LFSCSI_TEST_IMAGE %q names a tag", image))
	repository, tag := image[:colon], image[colon+1:]
	// The image is on the nodes already: it is never pulled.
	run("helm", "install", release, "charts/gitlfs-csi", "--namespace", namespace, "--create-namespace",
		"--set", "image.repository="+repository, "--set", "image.tag="+tag, "--set", "image.pullPolicy=Never",
		"--wait", "--timeout", "5m")
})

var _ = ginkgo.AfterSuite(func() {
	for _, name := range []string{"gitlfs-csi", "gitlfs-csi-provisioner"} {
		run("kubectl", "logs", "--namespace", namespace, "--selector", "app.kubernetes.io/name="+name,
			"--all-containers", "--prefix", "--tail", "-1")
	}
	run("helm", "uninstall", release, "--namespace", namespace, "--wait")
})
