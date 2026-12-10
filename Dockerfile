# syntax=docker/dockerfile:1
# MCPortal with the runtimes that stdio MCP servers need: Node.js with npm and
# npx, uv with CPython 3.12 and 3.13, and git. See docs/deployment.md.

FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie@sha256:523e75d7317f946a01ec5c2be132f9b54a7440a23c82cc1c05410652921e8001 AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/mcportal ./cmd/mcportal

FROM ghcr.io/astral-sh/uv:0.13.14@sha256:c27ad011934a5ce853963fef628d402706dac38f6621bf9ccdae416e8fb225e8 AS uv

# Node.js (current LTS) on Debian 13 slim.
FROM node:26.15.0-trixie-slim@sha256:d1bc497dd8ceb2b022365a924f667bca16d1cfe64079911ede70f426a8346818
RUN apt-get update \
 && apt-get install -y --no-install-recommends tini ca-certificates tzdata git \
 && rm -rf /var/lib/apt/lists/*
COPY --from=uv /uv /uvx /usr/local/bin/

# CPython 3.12 and 3.13 live in the image, readable for everyone. Servers
# without --python get 3.12.
ENV UV_PYTHON_INSTALL_DIR=/opt/uv-python \
    UV_PYTHON=3.12
RUN uv python install 3.12 3.13 && uv cache clean

# MCPortal runs as root so that it can start the stdio servers as the
# unprivileged user mcportal-run (MCPORTAL_CHILD_UID/GID). /data holds the
# database and is private to MCPortal (0700). /cache is the home and the
# package cache of the servers, so that restarts and on-demand starts do
# not download everything again.
RUN groupadd -g 10001 mcportal-run \
 && useradd -u 10001 -g mcportal-run -d /cache/home -M -s /usr/sbin/nologin mcportal-run \
 && mkdir -p /data /config /cache/home /cache/npm /cache/uv /cache/xdg \
 && chmod 0700 /data \
 && chown -R 10001:10001 /cache && chmod 0700 /cache/home
COPY --from=build /out/mcportal /usr/local/bin/mcportal

ENV MCPORTAL_CONFIG=/config/mcp.json \
    MCPORTAL_DATA=/data \
    MCPORTAL_CHILD_UID=10001 \
    MCPORTAL_CHILD_GID=10001 \
    HOME=/cache/home \
    NPM_CONFIG_CACHE=/cache/npm \
    UV_CACHE_DIR=/cache/uv \
    XDG_CACHE_HOME=/cache/xdg
VOLUME ["/data", "/cache"]
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD ["/usr/local/bin/mcportal", "healthcheck"]
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/mcportal"]
CMD ["serve"]
