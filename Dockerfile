# syntax=docker/dockerfile:1
# MCPortal with the runtimes that stdio MCP servers need: Node.js with npm and
# npx, uv with CPython 3.12 and 3.13, and git. Servers with "package" in mcp.json
# are installed once into /packages (at the exact version, from the lock file)
# and started from there. See docs/deployment.md.

FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie@sha256:0927a69e8e51ee2a7c8a9eebd81faf0dc9b363f3192a7e84f8c9b41635565f3c AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=
ARG DATE=
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${DATE}" -o /out/mcportal ./cmd/mcportal

FROM ghcr.io/astral-sh/uv:0.13.17@sha256:8378047194bd6f361220fb1a9af9cebb3f348ae967f2c7d5997d47fc3dd64fe9 AS uv

# Node.js (current LTS) on Debian 13 slim.
FROM node:26.15.0-trixie-slim@sha256:d1bc497dd8ceb2b022365a924f667bca16d1cfe64079911ede70f426a8346818
RUN apt-get update \
 && apt-get install -y --no-install-recommends tini ca-certificates tzdata git \
 && rm -rf /var/lib/apt/lists/*
COPY --from=uv /uv /uvx /usr/local/bin/

# CPython 3.12 and 3.13 live in the image, readable for everyone, with the
# standard library compiled so that a first start does not compile it. Servers
# without --python (or "python") get 3.12. Packages never download an
# interpreter: one that is not here fails with a clear error.
ENV UV_PYTHON_INSTALL_DIR=/opt/uv-python \
    UV_PYTHON=3.12
RUN uv python install --compile-bytecode 3.12 3.13 && uv cache clean

# MCPortal runs as root so that it can start the stdio servers as the
# unprivileged user mcportal-run (MCPORTAL_CHILD_UID/GID). /data holds the
# database and is private to MCPortal (0700). /cache is the home and the
# package cache of the servers, so that restarts and on-demand starts do
# not download everything again. /packages holds the installed packages of
# servers with "package" and the lock file: the volume is root-owned (0755),
# so that a server cannot add packages or change the lock file; MCPortal
# creates the install directories and the servers' UID fills them.
RUN groupadd -g 10001 mcportal-run \
 && useradd -u 10001 -g mcportal-run -d /cache/home -M -s /usr/sbin/nologin mcportal-run \
 && mkdir -p /data /config /packages /cache/home /cache/npm /cache/uv /cache/xdg \
 && chmod 0700 /data && chmod 0755 /packages \
 && chown -R 10001:10001 /cache && chmod 0700 /cache/home
COPY --from=build /out/mcportal /usr/local/bin/mcportal

ENV MCPORTAL_CONFIG=/config/mcp.json \
    MCPORTAL_DATA=/data \
    MCPORTAL_PACKAGES=/packages \
    MCPORTAL_CHILD_UID=10001 \
    MCPORTAL_CHILD_GID=10001 \
    HOME=/cache/home \
    NPM_CONFIG_CACHE=/cache/npm \
    UV_CACHE_DIR=/cache/uv \
    XDG_CACHE_HOME=/cache/xdg
VOLUME ["/data", "/cache", "/packages"]
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD ["/usr/local/bin/mcportal", "healthcheck"]
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/mcportal"]
CMD ["serve"]
