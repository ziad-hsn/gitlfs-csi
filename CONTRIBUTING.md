# Contributing

## Build and test

You need Go (the version in `go.mod`), `golangci-lint`, Helm, Docker, `git` and `git-lfs`.

```sh
make build
make lint
make test-servers          # a Git server and an LFS server in a container
. bin/test-servers.env     # where they are, for the tests
make test
```

The tests use real services and fail where one is missing:

| Packages | Need |
|---|---|
| `internal/gitproto`, `internal/lfs`, `internal/store`, `internal/metrics` | a Git server and an LFS server |
| `internal/repository` | an API server |
| `internal/mount` | the right to mount |
| `internal/csi`, `cmd/gitlfs-csi` | all three |

### Git server and LFS server

`make test-servers` starts Gitea in a container, makes a repository for the tests in it and writes
the variables below to `bin/test-servers.env`. `make test-servers-stop` removes the container.

To run the tests against other servers, set the variables yourself:

| Variable | Meaning |
|---|---|
| `LFSCSI_TEST_GIT_URL` | Smart HTTP URL of the test repository, ending in `.git` |
| `LFSCSI_TEST_GIT_USERNAME` | Basic-auth user name |
| `LFSCSI_TEST_GIT_PASSWORD` | Basic-auth password or access token |
| `LFSCSI_TEST_GIT_REDIRECT_URL` | A URL the Git server answers with a redirect, such as the old URL of a renamed repository |
| `LFSCSI_TEST_COMMIT` | Commit whose tree contains the manifest |
| `LFSCSI_TEST_MANIFEST` | Path of the manifest in that tree |
| `LFSCSI_TEST_NON_TIP_COMMITS` | Comma-separated commits that have a parent and that no branch or tag points at |
| `LFSCSI_TEST_SHA256_GIT_URL` | The same repository in the SHA-256 object format |
| `LFSCSI_TEST_SHA256_COMMIT` | Its commit whose tree contains the manifest |
| `LFSCSI_TEST_SHA256_NON_TIP_COMMITS` | Its commits that have a parent and that no branch or tag points at |
| `LFSCSI_TEST_BRANCH` | Branch whose tip is `LFSCSI_TEST_COMMIT` |
| `LFSCSI_TEST_MOVING_BRANCH` | Branch in both repositories that the tests move; it starts at the first commit |
| `LFSCSI_TEST_TAG` | Tag in both repositories that points at `LFSCSI_TEST_COMMIT` and has no tag object |
| `LFSCSI_TEST_ANNOTATED_TAG` | Tag in both repositories with a tag object, on the first commit |
| `LFSCSI_TEST_LFS_URL` | URL of the LFS API the repository uses |
| `LFSCSI_TEST_LFS_USERNAME` | Basic-auth user name for the LFS server |
| `LFSCSI_TEST_LFS_PASSWORD` | Basic-auth password or access token for the LFS server |

The manifest is the output of `sha256sum` run in its own directory over every other file there.
It must list at least one file stored in LFS and one stored in Git. The repository must be
private and have a `main` branch. The commit needs at least four LFS objects, and a few megabytes
stored in Git, so that its pack does not arrive in one read. The first of the non-tip commits is
fetched whole by several tests, so it should be small.

`TestFetchEveryObject` and `TestEnsureTheWholeCommit` download every LFS object of the commit.
They run only when `LFSCSI_TEST_ALL_OBJECTS_DIR` names a directory with room for them.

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
its volumes through a controller service, which a driver for inline ephemeral volumes does not
have, so the tests that need one are skipped; `cmd/gitlfs-csi/sanity_test.go` names them.
`make test` runs it too.

## Generated files

The CRD in `charts/gitlfs-csi/crds` and the DeepCopy methods are generated from
`internal/repository/types.go`, and `deploy/gitlfs-csi.yaml` is the chart rendered with its
default values. After changing that package or the chart, run `make generate manifests render`.
`make verify-generated` fails when one of them is out of date, and so does CI.

## Changes

A pull request runs the checks in `.github/workflows/ci.yml`: build, vet, lint, the generated
files, the licences of the dependencies, known vulnerabilities, every test under the race
detector, and a build of the image.

A change in behaviour comes with a test that fails without it. Tests talk to real servers, a
real API server and real mounts; none of them replaces one with a stand-in.

Commit messages are one short line that says what the commit does.
