# Contributing to MCPortal

Thank you for helping. Bug reports, ideas, documentation fixes and code are all welcome.

By taking part you agree to follow the [Code of Conduct](CODE_OF_CONDUCT.md). To report a security problem, **do not open an issue**; see [SECURITY.md](SECURITY.md).

## Ask first for larger changes

For anything bigger than a small fix, please open an issue first and describe the problem and the idea. MCPortal decides which bot may call which server, so design questions (unlocks, grants, the separation of the servers) are better settled before code is written. [docs/SPEC.md](docs/SPEC.md) describes the design.

## Build and test

You need Go (the version in `go.mod`).

```sh
go build ./cmd/mcportal
gofmt -l .                 # must print nothing
go vet ./...
golangci-lint run          # golangci-lint v2, config in .golangci.yml
go test -race -count=1 ./...
```

Some checks need more than the Go toolchain; CI runs them and you can too:

- `contrib/container-test.sh <image>` tests a built image: runtimes, the separation of the servers' user, `mcportal doctor` and the health check (needs Docker).
- `contrib/check-platforms.sh <image>` checks that a multi-arch image has `linux/amd64` and `linux/arm64` (needs `jq`; `go test ./contrib/` covers it).
- `shellcheck contrib/*.sh` checks the shell scripts.
- `TestContractWithRealApprok` in `internal/approk` runs the approval binding against a real [approk](https://github.com/WackEarl/approk) binary; set `MCPORTAL_APPROK_BIN` to its path (it skips without it). To move the pin, take the SHA256SUMS of the approk release and replace `APPROK_VERSION` and `APPROK_SHA256` in both jobs of `.github/workflows/ci.yml` (Dependabot cannot do that).
- The child UID tests (`TestChildUIDAndGID`) need root.

## Style

- `gofmt` and `go vet` are clean, and `golangci-lint` reports nothing.
- Keep it simple: standard library first, a new dependency needs a reason.
- `context.Context` is the first parameter and is never stored in a struct.
- Errors are returned with context; user-facing messages are plain English.
- Comments explain *why*, not what.
- Anything that changes who may call what, what a grant covers or what a stdio server can reach needs a test that fails without the change.

## Tests

Every change needs tests. For a bug fix, write the regression test first and check that it fails without the fix. For a new feature, test the normal path and the refusal paths (wrong bot, expired or reused grant, bad input).

## Pull requests

1. Fork the repository and create a branch from `main`.
2. Make one coherent change per pull request, with tests and documentation (`README.md`, `docs/`, `docs/SPEC.md` when the design changes, `examples/` for new options).
3. Add a line to the `Unreleased` section of [CHANGELOG.md](CHANGELOG.md) for anything a user would notice.
4. Make sure the checks above pass; CI runs them too and must be green.
5. Open the pull request and fill in the template. Describe the problem, the change and how you tested it.

Commit messages are short and in the imperative ("Fix stale grant after reload"). Write issues, pull requests, comments and code comments in English.

## Releases

Maintainers cut releases from version tags; see [docs/releasing.md](docs/releasing.md) for the pipeline and how to verify a release.

## Licence

By contributing you agree that your contribution is licensed under the [MIT licence](LICENSE) of the project.
