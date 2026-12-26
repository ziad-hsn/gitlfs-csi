GO ?= go
HELM ?= helm
ENVTEST ?= $(GO) run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25

.PHONY: build test test-servers test-servers-stop sanity e2e-servers e2e e2e-external lint render verify-generated

# The version a build reports: the tag of the commit, or the commit when it has none.
VERSION ?= $(shell git describe --tags --always --dirty)

build:
	$(GO) build -ldflags "-X main.version=$(VERSION)" -o bin/gitlfs-csi ./cmd/gitlfs-csi

# The tests start an API server from the binaries setup-envtest downloads. TESTFLAGS goes to
# go test, for example TESTFLAGS=-race. The cluster tests of test/e2e have targets of their own.
test:
	KUBEBUILDER_ASSETS="$$($(ENVTEST) use --bin-dir $(CURDIR)/bin/envtest -p path)" $(GO) test $(TESTFLAGS) ./cmd/... ./internal/...

# A Git server and an LFS server for the tests, in a container. Load the variables it writes
# with ". bin/test-servers.env" before "make test".
test-servers:
	mkdir -p bin
	test/servers/start.sh bin/test-servers.env

test-servers-stop:
	docker rm -f gitlfs-csi-test-servers

# csi-sanity, the conformance tests of the kubernetes-csi project, against a running driver.
sanity:
	KUBEBUILDER_ASSETS="$$($(ENVTEST) use --bin-dir $(CURDIR)/bin/envtest -p path)" $(GO) test -count=1 -v -run '^TestSanity$$' ./cmd/gitlfs-csi

# A Git server for the cluster tests, in the cluster kubectl reaches. Load the variables it writes
# with ". bin/e2e-servers.env" before "make e2e" and "make e2e-external".
e2e-servers:
	mkdir -p bin
	test/servers/start-in-cluster.sh bin/e2e-servers.env

# The cluster tests. They install the chart with the image LFSCSI_TEST_IMAGE, which the nodes of
# the cluster hold already, and uninstall it at the end.
e2e:
	$(GO) test -count=1 -timeout 60m ./test/e2e -ginkgo.v -kubeconfig="$${KUBECONFIG:-$$HOME/.kube/config}"

# The storage tests of the Kubernetes e2e suite for external drivers, of release
# KUBERNETES_VERSION, against the chart installed with the image LFSCSI_TEST_IMAGE.
e2e-external:
	test/external-e2e/run.sh

lint:
	golangci-lint run

# The manifest for an install without Helm: the chart with its default values, after the
# namespace it is installed into.
render:
	{ printf 'apiVersion: v1\nkind: Namespace\nmetadata:\n  name: gitlfs-csi\n'; \
	  $(HELM) template gitlfs-csi charts/gitlfs-csi --namespace gitlfs-csi; } > deploy/gitlfs-csi.yaml

# Fails when the manifest is not what the chart produces.
verify-generated: render
	git diff --exit-code -- deploy
