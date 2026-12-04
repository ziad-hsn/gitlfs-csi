# The driver, and the programs it runs: git and git-lfs.
FROM golang:latest AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=development
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /gitlfs-csi ./cmd/gitlfs-csi
# The licence texts of everything linked into the binary, which the image distributes.
RUN go run github.com/google/go-licenses@latest save ./cmd/gitlfs-csi --save_path=/licenses

# The Debian base of the Kubernetes project, which the kubernetes-csi drivers that need programs
# of a distribution use. Its registry has release tags only. Debian's packages bring their own
# licence texts, in /usr/share/doc.
FROM registry.k8s.io/build-image/debian-base:trixie-v1.0.1
RUN apt update && apt upgrade -y && clean-install ca-certificates git git-lfs
# The user git runs as. The DaemonSet names it by number, with -git-user.
RUN groupadd --system --gid 65532 git && \
    useradd --system --uid 65532 --gid 65532 --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin git
COPY --from=build /gitlfs-csi /gitlfs-csi
COPY --from=build /licenses /licenses
# The driver mounts volumes, so it runs as root.
ENTRYPOINT ["/gitlfs-csi"]
