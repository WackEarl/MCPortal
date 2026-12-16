# syntax=docker/dockerfile:1
# The dummy MCP server of the end-to-end tests. Build context: the e2e directory.
# Both base images are the ones of approk's Dockerfile, pinned by digest.
FROM golang:1.27.5-alpine3.25@sha256:373193bcdbf03ded14f4fce730caddd5fd877bebf719d7829c50a75589e45c8d AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/dummymcp ./cmd/dummymcp
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/dummymcp ./cmd/dummymcp

FROM alpine:3.25.0@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
COPY --from=build /out/dummymcp /usr/local/bin/dummymcp
EXPOSE 9000 9001
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/dummymcp"]
