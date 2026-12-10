# MCPortal

An MCP hub written in Go that bundles many MCP servers (stdio and HTTP) behind one endpoint, with on-demand start/sleep, tool filters and **human-approved unlocks** for locked servers. Approvals preferably go through [approk](https://github.com/WackEarl/approk); MCPortal also works standalone with its own password page and admin CLI.

Sister project of [approk](https://github.com/WackEarl/approk): the two complement each other.

## Status

**Design phase, not usable yet.** No code has been written so far. The design is described in [docs/SPEC.md](docs/SPEC.md).

## License

[MIT](LICENSE)
