<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/logo-dark.svg">
    <img src="assets/logo.svg" alt="MCPortal logo" width="440">
  </picture>
</p>

# MCPortal

An MCP hub written in Go that bundles many MCP servers (stdio and HTTP) behind one endpoint, with on-demand start/sleep, tool filters and **human-approved unlocks** for locked servers. MCPortal works together with [approk](https://github.com/WackEarl/approk), which then handles the approvals, but it also works standalone with its own password page and admin CLI.

## Status

**Work in progress, for test setups only.** The design is described in [docs/SPEC.md](docs/SPEC.md); the work packages are implemented one by one.

Implemented so far: config with hot reload, stdio and Streamable HTTP upstreams with on-demand start, idle sleep and reconnects, the `/hub` endpoint with its meta-tools, bot authentication with one Bearer token per bot, locked servers with unlock requests, time-window and single-call grants, an audit log, the `mcportal token`, `mcportal unlock` and `mcportal audit` commands, the password page `/unlock`, [approvals through approk](docs/approk.md) and [container wake](docs/deployment.md#container-wake) for HTTP servers.

Every bot needs its own token; `/hub` refuses all requests until one exists:

```sh
mcportal token create my-bot   # prints the token once; only its SHA-256 is stored
mcportal token list            # bots, token prefixes, last use
mcportal token rotate my-bot   # new token, the old one stops working
mcportal token revoke my-bot
mcportal audit --bot my-bot
```

Bots send it as `Authorization: Bearer <token>`. Behind a reverse proxy set `MCPORTAL_TRUSTED_PROXIES` (comma-separated CIDRs) so that failed attempts are counted per client address. Per-bot limits: `MCPORTAL_BOT_RATE` (requests per second, default 50, 0 = unlimited), `MCPORTAL_BOT_BURST` (default 200) and `MCPORTAL_BOT_CONCURRENCY` (concurrent requests, default 64, 0 = unlimited).

### Password page

The operator decides unlock requests on `/unlock` (or with `mcportal unlock`). The page is off until a password exists:

```sh
mcportal passwd        # reads the password twice from stdin (no echo on a terminal)
mcportal totp enable   # optional; needs MCPORTAL_SECRET_KEY (32 bytes, e.g. "openssl rand -hex 32")
```

With `MCPORTAL_PUBLIC_URL` set, a locked call answers with `unlockUrl`, the link to its request on the page; the link alone unlocks nothing. Cookies are `Secure` unless `MCPORTAL_PUBLIC_URL` starts with `http://` (plain http on a LAN).

## Container

The image `ghcr.io/wackearl/mcportal` brings Node.js, uv with CPython 3.12 and 3.13, and git for the stdio servers, and runs them under their own UID. Setup, permissions and `mcportal doctor`: [docs/deployment.md](docs/deployment.md); verifying a release: [docs/releasing.md](docs/releasing.md); moving bots from another hub: [docs/migration.md](docs/migration.md).

## Development

Requires the Go version from `go.mod`.

```sh
go test -race -count=1 ./...
golangci-lint run ./...
go run ./cmd/mcportal validate --config mcp.json
```

## License

[MIT](LICENSE)
