GO ?= go
CONTROLLER_GEN ?= $(GO) run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.23.0
ENVTEST ?= $(GO) run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25

.PHONY: build test lint generate manifests

# The version a build reports: the tag of the commit, or the commit when it has none.
VERSION ?= $(shell git describe --tags --always --dirty)

build:
	$(GO) build -ldflags "-X main.version=$(VERSION)" -o bin/lfs-csi-driver ./cmd/lfs-csi-driver

# The tests of internal/repository start an API server from the binaries setup-envtest downloads.
test:
	KUBEBUILDER_ASSETS="$$($(ENVTEST) use --bin-dir $(CURDIR)/bin/envtest -p path)" $(GO) test ./...

lint:
	golangci-lint run

generate:
	$(CONTROLLER_GEN) object paths=./internal/repository

manifests:
	$(CONTROLLER_GEN) crd paths=./internal/repository output:crd:dir=deploy/crd
