# The driver as a static binary in an image that holds, besides it, CA certificates and licence
# texts: no shell, no git, no git-lfs.
FROM golang:latest AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=development
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /gitlfs-csi ./cmd/gitlfs-csi
# The licence texts of everything linked into the binary, which the image distributes.
RUN go run github.com/google/go-licenses@latest save ./cmd/gitlfs-csi --save_path=/licenses

# The driver mounts volumes, so it runs as root.
FROM gcr.io/distroless/static:latest
COPY --from=build /gitlfs-csi /gitlfs-csi
COPY --from=build /licenses /licenses
ENTRYPOINT ["/gitlfs-csi"]
