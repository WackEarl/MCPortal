# syntax=docker/dockerfile:1
# Probe MCP server for testing the Docker sandbox (see main.go). Build from the
# repository root:
#   docker buildx build -f contrib/sandbox-probe/Dockerfile --platform linux/amd64,linux/arm64 .
# The probe-image workflow does this and pushes ghcr.io/wackearl/mcportal-probe.
FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie@sha256:523e75d7317f946a01ec5c2be132f9b54a7440a23c82cc1c05410652921e8001 AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w" -o /out/probe ./contrib/sandbox-probe

FROM gcr.io/distroless/static-debian13@sha256:4c2cd1dee442c9a99924a378c7c126fac8fef14771579ef567c3f2bdd7a5122a
COPY --from=build /out/probe /probe
ENTRYPOINT ["/probe"]
