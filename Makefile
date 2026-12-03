GO ?= go
CONTROLLER_GEN ?= $(GO) run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.23.0

.PHONY: build test lint generate manifests

build:
	$(GO) build -o bin/lfs-csi-driver ./cmd/lfs-csi-driver

test:
	$(GO) test ./...

lint:
	golangci-lint run

generate:
	$(CONTROLLER_GEN) object paths=./internal/repository

manifests:
	$(CONTROLLER_GEN) crd paths=./internal/repository output:crd:dir=deploy/crd
