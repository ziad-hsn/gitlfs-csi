GO ?= go
HELM ?= helm
ENVTEST ?= $(GO) run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25

.PHONY: build test test-servers test-servers-stop sanity lint render verify-generated

# The version a build reports: the tag of the commit, or the commit when it has none.
VERSION ?= $(shell git describe --tags --always --dirty)

build:
	$(GO) build -ldflags "-X main.version=$(VERSION)" -o bin/gitlfs-csi ./cmd/gitlfs-csi

# The tests start an API server from the binaries setup-envtest downloads. TESTFLAGS goes to
# go test, for example TESTFLAGS=-race.
test:
	KUBEBUILDER_ASSETS="$$($(ENVTEST) use --bin-dir $(CURDIR)/bin/envtest -p path)" $(GO) test $(TESTFLAGS) ./...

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
