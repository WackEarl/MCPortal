# MCPortal

An MCP hub written in Go that bundles many MCP servers (stdio and HTTP) behind one endpoint, with on-demand start/sleep, tool filters and **human-approved unlocks** for locked servers. Approvals preferably go through [approk](https://github.com/WackEarl/approk); MCPortal also works standalone with its own password page and admin CLI.

Sister project of [approk](https://github.com/WackEarl/approk): the two complement each other.

## Status

**Work in progress, for test setups only.** The design is described in [docs/SPEC.md](docs/SPEC.md); the work packages are implemented one by one.

Implemented so far: config with hot reload, stdio and Streamable HTTP upstreams with on-demand start, idle sleep and reconnects, and the `/hub` endpoint with its meta-tools. Bot authentication and unlocks are not implemented yet:

- `mcportal serve` only starts with `MCPORTAL_INSECURE_NO_AUTH=1`, which serves `/hub` **without authentication**. Never expose such a setup.
- Tools covered by `unlock` stay locked; `request_unlock` and `lock_server` answer `not_implemented`.

## Development

Requires the Go version from `go.mod`.

```sh
go test -race -count=1 ./...
golangci-lint run ./...
go run ./cmd/mcportal validate --config mcp.json
```

## License

[MIT](LICENSE)
