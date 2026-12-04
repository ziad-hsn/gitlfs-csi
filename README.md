# gitlfs-csi

A Kubernetes CSI driver that mounts a Git LFS repository at a pinned commit into pods as a
read-only inline ephemeral volume.

It talks to the Git server and the LFS server over HTTP only: Git smart HTTP protocol version 2
for the commit's tree, and the Git LFS batch API with basic transfer for the objects. It does not
run `git` or `git-lfs`.

Under development. The driver binary works and is tested against real servers; there is no
container image and no deployment manifest yet.

## Build and test

```sh
make build
make lint
make test
make sanity
```

`make sanity` runs [csi-sanity](https://github.com/kubernetes-csi/csi-test/tree/master/pkg/sanity),
the conformance tests of the kubernetes-csi project, against a running driver. That suite makes
its volumes through a controller service, which a driver for inline ephemeral volumes does not
have, so the tests that need one are skipped; `cmd/gitlfs-csi/sanity_test.go` names them.
`make test` runs it too.

The CRD in `charts/gitlfs-csi/crds` and the DeepCopy methods are generated from
`internal/repository/types.go`, and `deploy/gitlfs-csi.yaml` is the chart rendered with its
default values. After changing that package or the chart, run `make generate manifests render`;
`make verify-generated` fails when one of them is out of date.

The tests use real services and fail where one is missing:

| Packages | Need |
|---|---|
| `internal/gitproto`, `internal/lfs`, `internal/store` | a Git server and an LFS server |
| `internal/repository` | an API server |
| `internal/mount` | the right to mount |
| `internal/csi` | all three |

### Git server and LFS server

| Variable | Meaning |
|---|---|
| `LFSCSI_TEST_GIT_URL` | Smart HTTP URL of the test repository, ending in `.git` |
| `LFSCSI_TEST_GIT_USERNAME` | Basic-auth user name |
| `LFSCSI_TEST_GIT_PASSWORD` | Basic-auth password or access token |
| `LFSCSI_TEST_COMMIT` | Commit whose tree contains the manifest |
| `LFSCSI_TEST_MANIFEST` | Path of the manifest in that tree |
| `LFSCSI_TEST_NON_TIP_COMMITS` | Comma-separated commits that have a parent and that no branch or tag points at |
| `LFSCSI_TEST_LFS_URL` | URL of the LFS API the repository uses |
| `LFSCSI_TEST_LFS_USERNAME` | Basic-auth user name for the LFS server |
| `LFSCSI_TEST_LFS_PASSWORD` | Basic-auth password or access token for the LFS server |

The manifest is the output of `sha256sum` run in its own directory over every other file there.
It must list at least one file stored in LFS and one stored in Git. The repository must be
private and have a `main` branch. The commit needs at least two LFS objects; the tests download
the two smallest. The first of the non-tip commits is fetched whole by several tests, so it
should be small.

`TestFetchEveryObject` and `TestEnsureTheWholeCommit` download every LFS object of the commit.
They run only when `LFSCSI_TEST_ALL_OBJECTS_DIR` names a directory with room for them.

### API server

The tests start a `kube-apiserver` and an `etcd` from the directory that `KUBEBUILDER_ASSETS`
names. `make test` downloads both with `setup-envtest` and sets the variable.

### Mounts

The tests make real mounts in a mount namespace of their own, so nothing they mount reaches the
rest of the system. Root gets that namespace directly. Any other user gets it through a user
namespace, which works where the kernel lets unprivileged user namespaces mount. Ubuntu 24.04 and
later restrict that through AppArmor (`kernel.apparmor_restrict_unprivileged_userns`); there the
tests that mount fail unless they run as root, and the other tests of the two packages still run.
