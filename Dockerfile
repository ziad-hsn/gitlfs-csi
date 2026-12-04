# The driver as a static binary in an image that holds nothing else but CA certificates:
# no shell, no git, no git-lfs.
FROM golang:latest AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=development
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /gitlfs-csi ./cmd/gitlfs-csi

# The driver mounts volumes, so it runs as root.
FROM gcr.io/distroless/static:latest
COPY --from=build /gitlfs-csi /gitlfs-csi
ENTRYPOINT ["/gitlfs-csi"]
