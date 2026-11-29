# syntax=docker/dockerfile:1
#
# camsim image (docs/design.md, chapter 14). Build from the repository root:
#
#   docker build -f deploy/Dockerfile -t network-camsim:dev .
#
# or let deploy/compose.yaml build it. Stages:
#
#   ffmpeg  alpine + ffmpeg and curl (also used by deploy/e2e.sh to run
#           ffprobe and curl)
#   media   generates the sample video with media/gen.sh
#   build   builds a static camsim binary (cross-compiled for TARGETPLATFORM)
#   final   distroless/static: camsim, the sample video and a default config

ARG GO_VERSION=1.27
ARG ALPINE_VERSION=3.22

# The sample video does not depend on the target platform, so ffmpeg runs on
# the build platform.
FROM --platform=$BUILDPLATFORM alpine:${ALPINE_VERSION} AS ffmpeg
RUN apk add --no-cache ffmpeg curl

FROM ffmpeg AS media
COPY media/gen.sh /src/gen.sh
RUN sh /src/gen.sh /out

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
# Only the Go sources, so docs or deploy/*.yaml changes keep this cached.
COPY cmd/ cmd/
COPY internal/ internal/
ARG TARGETOS TARGETARCH
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
	CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
	go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/camsim ./cmd/camsim

# Runs as root: ip mode needs CAP_NET_ADMIN (granted with cap_add) to add IP
# aliases, and binds the privileged ports 554 and 80.
FROM gcr.io/distroless/static-debian13 AS final
COPY --from=build /out/camsim /usr/local/bin/camsim
COPY --from=media /out/ /usr/share/camsim/media/
COPY deploy/camsim.yaml /etc/camsim/camsim.yaml
ENTRYPOINT ["/usr/local/bin/camsim"]
CMD ["serve", "-c", "/etc/camsim/camsim.yaml"]
