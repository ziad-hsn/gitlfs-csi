# gitlfs-csi

A Kubernetes CSI driver that mounts a Git LFS repository at a pinned commit into pods as a
read-only inline ephemeral volume.

The node fetches the commit's tree and its LFS objects over HTTP, keeps them in a store that all
pods of the node share, and mounts the tree into the pod. Pods that use the same commit share one
download, and an LFS object that several commits contain is stored once.

The driver speaks the Git smart HTTP protocol, version 2, and the Git LFS batch API itself. It
does not run `git` or `git-lfs`, and its image contains neither.

Under development. No release has been published yet.

## Requirements

- Kubernetes 1.29 or later: the `LFSRepository` resource uses CEL validation rules. Linux nodes.
- A Git server that offers smart HTTP with protocol version 2 and shallow fetches, and that serves
  a commit asked for by its id. The repository uses SHA-1 object ids.
- An LFS server with the batch API and the basic transfer. If it supports `Range` requests, an
  interrupted download continues where it stopped.
- Both servers are reached over HTTP or HTTPS, anonymously or with HTTP basic authentication.

The test suite passes against these servers:

| Git server | LFS server |
|---|---|
| Gitea | Gitea |
| GitLab | Sonatype Nexus Repository |

## Install

From a checkout of this repository, with Helm:

```sh
helm install gitlfs-csi charts/gitlfs-csi --namespace gitlfs-csi --create-namespace
```

or without:

```sh
kubectl apply -f deploy/gitlfs-csi.yaml
```

Both install a DaemonSet that runs the driver, privileged, on every node, the `LFSRepository`
resource and the access rights the driver needs. `charts/gitlfs-csi/values.yaml` lists the
settings. The one most clusters change is `store.hostPath`, the directory on each node that
holds what was fetched: it has to be on one file system and have room for the repositories the
node's pods mount.

## Use

An administrator names a repository, the Secret with its credentials, and the namespaces whose
pods may mount it. [`examples/lfsrepository.yaml`](examples/lfsrepository.yaml) is a complete
example:

```yaml
apiVersion: gitlfs-csi.ziad-hsn.github.io/v1alpha1
kind: LFSRepository
metadata:
  name: models
spec:
  git:
    url: https://git.example.com/team/models.git
    credentialsSecretRef:
      name: models-git
  allowedNamespaces:
    - default
```

Secrets are of type `kubernetes.io/basic-auth` and live in the driver's namespace. URLs and
credentials never appear in a pod.

A pod in an allowed namespace mounts a commit of it
([`examples/pod.yaml`](examples/pod.yaml)):

```yaml
  volumes:
    - name: models
      csi:
        driver: gitlfs-csi
        readOnly: true
        volumeAttributes:
          repository: models
          revision: 0123456789abcdef0123456789abcdef01234567
```

`repository` is the name of an `LFSRepository`. `revision` is the full id of a commit; a branch
or a tag is refused, so that a pod always gets the content it names. `readOnly: true` is
required.

The pod's containers start when the whole commit is on the node. While it is being fetched the
pod shows a `Fetching` event, then `Fetched`. When it cannot be fetched, the pod's events say
why: the repository does not exist or does not allow the pod's namespace, the server refused the
credentials, the commit or an object is missing, or the node's store is full.

## Limits

- Volumes are read-only and exist only as inline volumes of a pod. There are no
  PersistentVolumes.
- The whole commit is fetched before the pod starts; files are not loaded on first use.
- The files stored in Git, as opposed to LFS, are read into memory while a commit is fetched:
  at most 512 MiB of pack data, 1 GiB when unpacked, and a million files.
- A commit that contains a submodule, or a symbolic link that leaves the tree, is refused.
- SHA-256 repositories are not supported.
- SSH is not supported, and neither is any authentication other than HTTP basic.

## Metrics

With `-metrics-address` set, which the chart does, the driver serves Prometheus metrics at
`/metrics`: bytes and objects downloaded from LFS servers, the duration of fetches by result,
what the node's store holds, and the CSI calls by method and gRPC code.

## Security

The driver's container is privileged, because it mounts volumes into pods. It reads Secrets in
its own namespace only, and `LFSRepository` objects, which are cluster-scoped and meant to be
written by administrators. A pod cannot make the driver contact a server: it can only name a
repository that an administrator allowed for its namespace.

Messages that reach a pod's events are written by the driver and contain no URL and nothing a
server sent; the full error is in the driver's log.

To report a vulnerability, see [SECURITY.md](SECURITY.md).

## Development

See [CONTRIBUTING.md](CONTRIBUTING.md).
