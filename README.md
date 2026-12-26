# gitlfs-csi

A Kubernetes CSI driver that mounts the files of a Git repository, those stored in Git LFS
included, into pods as a read-only volume.

A volume names a repository and a commit, a branch or a tag. The node clones that one commit
with `git` and `git lfs` and mounts its files into the pod. A volume can be written into a pod,
or be a PersistentVolumeClaim that pods on any number of nodes use at the same time.

Under development. No release has been published yet.

## Requirements

- Kubernetes 1.25 or later, with Linux nodes.
- A Git repository that is reached over `http://` or `https://`, with SHA-1 or SHA-256 object
  ids. Its LFS files come from the endpoint the repository names, or from the one a volume sets.
- For a private repository: a user name and a password or token that the Git server takes over
  HTTP basic authentication.

The test suite runs `git` and `git lfs` against Gitea, with a SHA-1 and a SHA-256 repository.

## Install

From a checkout of this repository, with Helm:

```sh
helm install gitlfs-csi charts/gitlfs-csi --namespace gitlfs-csi --create-namespace
```

or without:

```sh
kubectl apply -f deploy/gitlfs-csi.yaml
```

Both install:

- a DaemonSet that runs the driver, privileged, on every node;
- a Deployment that makes the volumes for claims;
- the StorageClass `gitlfs-csi`;
- the access rights of the two, which are listed under [Security](#security).

`charts/gitlfs-csi/values.yaml` lists the settings. The one most clusters change is
`store.hostPath`, the directory on each node that holds the files of the volumes its pods use.

## Credentials

A pod gets its credentials through the ServiceAccount it runs as. The ServiceAccount lists
Secrets; each Secret holds a user name and a password or token, and says in an annotation which
URLs they are for.

[`examples/secret.yaml`](examples/secret.yaml):

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: git-example-com
  annotations:
    gitlfs-csi.ziad-hsn.github.io/git-0: https://git.example.com
type: kubernetes.io/basic-auth
stringData:
  username: reader
  password: change-me
```

[`examples/serviceaccount.yaml`](examples/serviceaccount.yaml):

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: git-reader
secrets:
  - name: git-example-com
```

The rules:

- A Secret counts when the ServiceAccount lists it, its type is `kubernetes.io/basic-auth`, it
  has both keys `username` and `password`, and it has at least one annotation whose key starts
  with `gitlfs-csi.ziad-hsn.github.io/git-`. More annotations (`git-1`, `git-2`) name more URLs.
- The value of an annotation is a server, such as `https://git.example.com`, or a path on one,
  such as `https://git.example.com/team` or `https://git.example.com/team/project.git`. The
  Secret is for that URL and everything below it.
- When several Secrets are for a URL, the one whose own URL is the longest is used: a Secret
  for one repository goes before one for its server. Two Secrets for the same URL are an error.
- A credential is sent only to the URLs it is for. That holds for the LFS server too, also when
  it is another host than the Git server: it gets a credential only from a Secret whose
  annotation names it.
- A Secret that the ServiceAccount lists and that does not exist is passed over, and the pod
  gets a `SecretNotFound` event.

Secrets are read each time a volume is cloned, so a changed token is used by the next clone.

What goes into `username` and `password`, by each forge's own documentation:

| Forge | Token | `username` | `password` |
|---|---|---|---|
| GitHub | personal access token | the account's user name | the token |
| GitHub | GitHub App installation token | `x-access-token` | the token |
| GitLab | personal, project or group access token | any text that is not empty | the token |
| GitLab | deploy token | the deploy token's own user name | the token |
| Bitbucket Cloud | repository access token | `x-token-auth` | the token |
| Bitbucket Cloud | API token | the Bitbucket user name, or `x-bitbucket-api-token-auth` | the token |
| Gitea | access token | the account's user name | the token |

## Use

### A volume in a pod

[`examples/pod.yaml`](examples/pod.yaml):

```yaml
spec:
  serviceAccountName: git-reader
  containers:
    - name: reader
      image: busybox
      command: ["ls", "-lR", "/project"]
      volumeMounts:
        - name: project
          mountPath: /project
          readOnly: true
  volumes:
    - name: project
      csi:
        driver: gitlfs-csi
        readOnly: true
        volumeAttributes:
          repository: https://git.example.com/team/project.git
          commit: 0123456789abcdef0123456789abcdef01234567
```

The volume is cloned for this pod when the pod starts, and removed with the pod.

### A claim

[`examples/claim.yaml`](examples/claim.yaml):

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: project
  annotations:
    gitlfs-csi.ziad-hsn.github.io/repository: https://git.example.com/team/project.git
    gitlfs-csi.ziad-hsn.github.io/branch: main
    gitlfs-csi.ziad-hsn.github.io/service-account: git-reader
spec:
  storageClassName: gitlfs-csi
  accessModes:
    - ReadOnlyMany
  resources:
    requests:
      storage: 1Gi
```

A claim carries the same settings as annotations. Pods on any number of nodes can use it; each
node clones the volume once, for all its pods, and removes it when the last of them is gone.

A branch or a tag of a claim is looked up once, when the claim gets its volume, and the volume
keeps that commit: every pod sees the same files for as long as the claim exists. For a later
commit, make a new claim. The lookup signs in with the Secrets of the ServiceAccount that
`service-account` names, or of the ServiceAccount `default` when the claim names none. A claim
that names a commit needs no lookup. The pods that use the claim sign in with their own
ServiceAccounts when a node clones the volume.

A claim has to name a size, as every claim does; the driver does not use it.

### Settings

As volume attributes of a pod's volume, or as annotations of a claim after the prefix
`gitlfs-csi.ziad-hsn.github.io/`:

| Name | Value |
|---|---|
| `repository` | The `http://` or `https://` URL of the Git repository, without a user name or password in it. Required. |
| `commit` | The full id of a commit: 40 hex characters in a SHA-1 repository, 64 in a SHA-256 one. |
| `branch` | A branch. The volume shows the commit the branch points at when the volume is set up: for a pod's own volume when the pod starts, for a claim when the claim gets its volume. |
| `tag` | A tag, looked up at the same moment as a branch. |
| `lfs-url` | The LFS endpoint, for a repository that does not name it in `.lfsconfig` and whose server does not serve it at the repository's URL followed by `/info/lfs`. |
| `no-progress-timeout` | How long a clone may go without receiving data before it is stopped, as a duration in whole seconds such as `90s` or `10m`. Five minutes when not set. A clone has no limit on its total time. |

One of `commit`, `branch` and `tag` is needed. `commit` may come with `branch`: the commit is
shown, and the volume is refused unless the branch contains it. A tag comes alone. A name the
driver does not know is an error, not ignored.

### Read-only

A volume cannot be written to. The driver takes a volume when the pod says `readOnly: true` for
it or its claim has the access mode `ReadOnlyMany`, and refuses one that says neither.

### What the pod sees

The pod's containers start when the whole commit is on the node. A pod that has to wait gets a
`Cloning` event and then `Cloned`, or `CloneFailed` with the cause: the server did not take the
credential, the repository, branch, tag or commit does not exist, the commit is not on the
branch, the server could not be reached or stopped sending. A claim that gets no volume has a
`ProvisioningFailed` event with the cause.

The volume holds the files of the commit as `git clone` writes them, with the files from LFS in
place of their pointers. It holds no `.git` directory.

## Metrics

With `-metrics-address` set, which the chart does, the driver on a node serves Prometheus
metrics at `/metrics`: the duration of clones by result
(`gitlfs_csi_clone_duration_seconds`), the volumes on the node (`gitlfs_csi_store_volumes`), and
the CSI calls by method and gRPC code. The provisioner serves the claims it made volumes for,
those it refused and how long each took.

## Security

- The driver on a node runs in a privileged container, because it mounts volumes into pods. It
  starts `git` and `git lfs` as a user of their own that is not root.
- A credential reaches `git` only when a server asks for it, and only for the URLs its Secret
  names. It is never in a command line, an environment variable or a file.
- The driver on a node and the provisioner may each read every ServiceAccount and every Secret
  of the cluster: a pod or a claim in any namespace names a ServiceAccount, and its Secrets hold
  the credentials. They read only the ServiceAccount a pod or claim names and the Secrets that
  ServiceAccount lists.
- The provisioner mounts nothing and runs without privileges. It may create and delete
  PersistentVolumes and read claims and StorageClasses.
- A message that reaches the events of a pod or a claim is written by the driver. It contains
  nothing a server sent; what `git` printed is in the driver's log.
- The files of a volume come from the repository its author names. A repository's content is
  not checked beyond what `git` checks.

To report a vulnerability, see [SECURITY.md](SECURITY.md).

## Development

See [CONTRIBUTING.md](CONTRIBUTING.md).
