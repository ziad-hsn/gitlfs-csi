# gitlfs-csi

A Kubernetes CSI driver that mounts a Git LFS repository at a pinned commit into pods as a
read-only inline ephemeral volume.

It talks to the Git server and the LFS server over HTTP only: Git smart HTTP protocol version 2
for the commit's tree, and the Git LFS batch API with basic transfer for the objects. It does not
run `git` or `git-lfs`.

Under development. No release has been published yet.

## Build and test

See [CONTRIBUTING.md](CONTRIBUTING.md). To report a vulnerability, see [SECURITY.md](SECURITY.md).
