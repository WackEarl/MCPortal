# MCPortal

An MCP hub written in Go that bundles many MCP servers (stdio and HTTP) behind one endpoint, with on-demand start/sleep, tool filters and **human-approved unlocks** for locked servers. MCPortal works together with [approk](https://github.com/WackEarl/approk), which then handles the approvals, but it also works standalone with its own password page and admin CLI.

## Status

**Work in progress, for test setups only.** The design is described in [docs/SPEC.md](docs/SPEC.md); the work packages are implemented one by one.

Implemented so far: config with hot reload, stdio and Streamable HTTP upstreams with on-demand start, idle sleep and reconnects, the `/hub` endpoint with its meta-tools, and locked servers with unlock requests, time-window and single-call grants, an audit log, the `mcportal unlock` and `mcportal audit` commands and [approvals through approk](docs/approk.md). Bot authentication is not implemented yet:

- `mcportal serve` only starts with `MCPORTAL_INSECURE_NO_AUTH=1`, which serves `/hub` **without authentication**; all requests then act as the bot `anonymous`. Never expose such a setup.

## Development

Requires the Go version from `go.mod`.

```sh
go test -race -count=1 ./...
golangci-lint run ./...
go run ./cmd/mcportal validate --config mcp.json
```

## License

[MIT](LICENSE)
