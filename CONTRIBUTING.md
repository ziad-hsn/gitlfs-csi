# Contributing

## Build and test

You need Go, `golangci-lint`, Helm 4, Docker, `git` and `git-lfs`. The `toolchain` line of
`go.mod` names the Go that CI uses; the `go` command fetches it unless `GOTOOLCHAIN` says otherwise.

```sh
make build
make lint
make test-servers          # a Git server with LFS in a container
. bin/test-servers.env     # where it is, for the tests
make test
```

The tests use real services and fail where one is missing. They run `git` and `git lfs`, so both
have to be installed.

| Packages | Need |
|---|---|
| `internal/git`, `internal/volumes`, `internal/metrics` | a Git server with LFS |
| `internal/credentials`, `internal/provisioner` | a Git server with LFS and an API server |
| `internal/mount` | the right to mount |
| `internal/csi`, `cmd/gitlfs-csi` | all three |

### Git server

`make test-servers` starts Gitea in a container, makes the repositories for the tests in it and
writes the variables below to `bin/test-servers.env`. `make test-servers-stop` removes the
container.

To run the tests against other servers, set the variables yourself:

| Variable | Meaning |
|---|---|
| `LFSCSI_TEST_GIT_URL` | HTTP URL of the test repository, ending in `.git` |
| `LFSCSI_TEST_GIT_USERNAME` | Basic-auth user name, for the Git server and its LFS |
| `LFSCSI_TEST_GIT_PASSWORD` | Basic-auth password or access token |
| `LFSCSI_TEST_GIT_REDIRECT_URL` | A URL the Git server answers with a redirect to a repository that has the first of `LFSCSI_TEST_NON_TIP_COMMITS`, such as the old URL of a renamed copy of the test repository |
| `LFSCSI_TEST_PUBLIC_GIT_URL` | A repository that anyone may read and that has `LFSCSI_TEST_COMMIT`, such as a public copy of the test repository |
| `LFSCSI_TEST_COMMIT` | Commit whose tree contains the manifest |
| `LFSCSI_TEST_MANIFEST` | Path of the manifest in that tree |
| `LFSCSI_TEST_NON_TIP_COMMITS` | Comma-separated commits that have a parent and that no branch or tag points at: first one without LFS files, last one with them |
| `LFSCSI_TEST_SHA256_GIT_URL` | The same repository in the SHA-256 object format |
| `LFSCSI_TEST_SHA256_COMMIT` | Its commit whose tree contains the manifest |
| `LFSCSI_TEST_SHA256_NON_TIP_COMMITS` | Its commits that have a parent and that no branch or tag points at, in the same order |
| `LFSCSI_TEST_BRANCH` | Branch whose tip is `LFSCSI_TEST_COMMIT` |
| `LFSCSI_TEST_MOVING_BRANCH` | Branch in both repositories that the tests move; it starts at the first commit |
| `LFSCSI_TEST_TAG` | Tag in both repositories that points at `LFSCSI_TEST_COMMIT` and has no tag object |
| `LFSCSI_TEST_ANNOTATED_TAG` | Tag in both repositories with a tag object, on the first commit |
| `LFSCSI_TEST_LFS_URL` | URL of the LFS API the repository uses |

The manifest is the output of `sha256sum` run in its own directory over every other file there.
It lists files stored in Git and files stored in LFS; the latter are named `*.bin`. The
two test repositories are private. The first of the non-tip commits has no files in LFS and is cloned by
many tests, so it should be small. Both repositories hold the same files, so that every test
runs against both object formats.

### API server

The tests start a `kube-apiserver` and an `etcd` from the directory that `KUBEBUILDER_ASSETS`
names. `make test` downloads both with `setup-envtest` and sets the variable.

### Mounts

The tests make real mounts in a mount namespace of their own, so nothing they mount reaches the
rest of the system. Root gets that namespace directly. Any other user gets it through a user
namespace, which works where the kernel lets unprivileged user namespaces mount. Ubuntu 24.04 and
later restrict that through AppArmor; there, either run the tests as root or switch the
restriction off for the session:

```sh
sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0
```

Without either, the tests that mount fail and the other tests of those packages still run.

### csi-sanity

`make sanity` runs [csi-sanity](https://github.com/kubernetes-csi/csi-test/tree/master/pkg/sanity),
the conformance tests of the kubernetes-csi project, against a running driver. That suite makes
its volumes through a CSI controller service. The driver has none: its provisioner writes the
volumes for claims itself. The tests that need one are skipped; `cmd/gitlfs-csi/sanity_test.go`
names them. `make test` runs it too.

## Cluster tests

`test/e2e` holds tests that run against a Kubernetes cluster with the driver installed from the
chart. They are written with [Ginkgo](https://onsi.github.io/ginkgo/) and the Kubernetes e2e
framework, as the tests of
[csi-driver-nfs](https://github.com/kubernetes-csi/csi-driver-nfs/tree/master/test/e2e) are.
`test/external-e2e` runs the storage tests of the Kubernetes e2e suite for external drivers. CI
runs both on a kind cluster with a control plane and two workers, `test/e2e/kind.yaml`. With
[kind](https://kind.sigs.k8s.io/) and `kubectl` installed:

```sh
kind create cluster --name gitlfs-csi --config test/e2e/kind.yaml
docker build --tag gitlfs-csi:e2e .
kind load docker-image --name gitlfs-csi gitlfs-csi:e2e
make e2e-servers               # a Git server with LFS in the cluster
. bin/e2e-servers.env          # where it is, for the tests
LFSCSI_TEST_IMAGE=gitlfs-csi:e2e make e2e
LFSCSI_TEST_IMAGE=gitlfs-csi:e2e KUBERNETES_VERSION=v1.37.0 make e2e-external
```

`make e2e-servers` runs the Gitea server of the tests in the cluster, at the address of a node and
port 30080, so that pods and the machine that runs the tests reach it at the same URL. It writes
the variables of the table above to `bin/e2e-servers.env`. `make e2e` and `make e2e-external`
install the chart with the image `LFSCSI_TEST_IMAGE`, which the nodes have to hold already, run,
and uninstall it. `KUBERNETES_VERSION` is the cluster's release, whose e2e suite is run.

The storage suite sees the driver through `test/external-e2e/testdriver.yaml`: an inline volume
marked read-only, so the suite runs the tests that only read a volume and skips those that write.
The claims the suite makes carry none of the driver's annotations; `test/e2e` tests claims.

## Generated files

`deploy/gitlfs-csi.yaml` is the chart rendered with its default values, by Helm v4.3.3, the
version CI installs; another version can lay the file out differently. After changing the chart,
run `make render`. `make verify-generated` fails when the file is out of date, and so does CI.

## Changes

A pull request runs the checks in `.github/workflows/ci.yml`: build, vet, lint, the generated
files, the licences of the dependencies, known vulnerabilities, every test under the race
detector, and a build of the image.

A change in behaviour comes with a test that fails without it. Tests talk to real servers, a
real API server and real mounts; none of them replaces one with a stand-in.

Commit messages are one short line that says what the commit does.
