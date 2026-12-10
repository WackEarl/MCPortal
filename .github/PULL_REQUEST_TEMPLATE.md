## What and why

<!-- The problem, and how this change solves it. Link the issue if there is one. -->

## How it was tested

<!-- New or changed tests. For a bug fix: the test fails without the fix. -->

## Checklist

- [ ] `gofmt -l .` prints nothing, `go vet ./...` and `golangci-lint run` are clean
- [ ] `go test -race -count=1 ./...` passes
- [ ] Tests cover the change (a bug fix has a regression test that failed before)
- [ ] Documentation is updated (`README.md`, `docs/`, `examples/` where relevant)
- [ ] `CHANGELOG.md` has a line under `Unreleased` for anything a user would notice
- [ ] No secrets, tokens or private hostnames in code, tests, logs or screenshots
