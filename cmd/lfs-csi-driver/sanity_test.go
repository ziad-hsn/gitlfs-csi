package main

import (
	"context"
	"log/slog"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/kubernetes-csi/csi-test/v5/pkg/sanity"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	"github.com/onsi/gomega"

	"github.com/ziad-hsn/gitlfs-csi/internal/repository/repositorytest"
)

// sanitySkips are the csi-sanity tests that are not run, with the reason for each. A key is a
// part of the full name of the tests it stands for.
var sanitySkips = map[string]string{
	"[Controller Server]": "The driver has no controller service: its volumes are inline ephemeral and come from a pod's spec. " +
		"The suite calls the controller all the same and gets UNIMPLEMENTED.",
	"Node Service NodeUnpublishVolume should remove target path": "The test makes its volume with CreateVolume of a controller service. " +
		"TestNodeUnpublishVolume in internal/csi checks that the target path is removed.",
}

// sanityTests is how many tests of csi-sanity v5.6.0 run and must pass: three of the Identity
// service, two of the node's information calls, and five of publish and unpublish requests that
// lack a field. Another number after an upgrade of csi-test means the skips need another look.
const sanityTests = 10

// TestSanity runs the csi-sanity suite of the kubernetes-csi project against a running driver.
//
// The suite creates the volumes it publishes through a controller service, which this driver
// does not have. Its checks of a publish that succeeds therefore do not apply; the tests in
// internal/csi cover that ground against real servers and real mounts.
func TestSanity(t *testing.T) {
	o := testOptions(t)
	config := repositorytest.Config(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- run(ctx, o, config, slog.New(slog.DiscardHandler)) }()

	cfg := sanity.NewTestConfig()
	cfg.Address = o.endpoint
	cfg.TargetPath = filepath.Join(t.TempDir(), "target")
	cfg.StagingPath = filepath.Join(t.TempDir(), "staging")
	sc := sanity.GinkgoTest(&cfg)
	gomega.RegisterFailHandler(ginkgo.Fail)

	suite, reporter := ginkgo.GinkgoConfiguration()
	for name, reason := range sanitySkips {
		t.Logf("skipping %q: %s", name, reason)
		suite.SkipStrings = append(suite.SkipStrings, regexp.QuoteMeta(name))
	}
	passed := -1
	ginkgo.ReportAfterSuite("count the tests that passed", func(report ginkgo.Report) {
		passed = report.SpecReports.WithLeafNodeType(types.NodeTypeIt).CountWithState(types.SpecStatePassed)
	})
	ginkgo.RunSpecs(t, "csi-sanity", suite, reporter)
	sc.Finalize()
	if passed != sanityTests {
		t.Errorf("%d tests of csi-sanity passed, want %d", passed, sanityTests)
	}

	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the driver stopped with %v", err)
		}
	case <-time.After(stopWait + 10*time.Second):
		t.Fatal("the driver did not stop")
	}
}
