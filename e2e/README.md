# End-to-end tests of approk and MCPortal

These tests start the published images of approk and MCPortal together with a
small dummy MCP server and walk through the approval flow like the three
parties of it do: a bot that calls a locked tool over `/hub`, an approver who
decides in approk (API and browser), and the operator who looks at the pages of
MCPortal. Most scenarios go over HTTP; the browser (Playwright) is only for what
only a browser shows.

The module is nested (`e2e/go.mod`), so `go test ./...` in the repository root
neither builds nor runs it.

## Where it runs

`.github/workflows/e2e.yml`: every night, for every tag `v*-rc*` and by hand
(Actions > E2E > Run workflow; the version of each image, a fast mode and a
strict mode can be chosen). It does not run for pull requests.

- **Images.** `e2e/scripts/resolve-image.sh` looks up the digest of the image
  index at ghcr.io. The default is the newest version tag of each image,
  release candidates included. The stack uses `image@sha256:...`, and the
  digests are in the job summary.
- **Failure report.** A red run opens an issue with the label `e2e` (or comments
  on the open one) and links the run; a green full run of the newest versions
  closes it. A fast run, or a run with a version chosen by hand, never closes
  it. No other channel is used. The `report` job is the only one with
  `issues: write` and runs no test code.
- **Evidence.** The artifact `e2e-artifacts` of the run holds `go-test.log`,
  `stack.log` (all containers), `known-issues.md`, `screenshots/` and, for a
  failed browser test, `traces/` (Playwright traces: open them with `npx
  playwright show-trace <file>` or at https://trace.playwright.dev). The
  artifact is kept for 7 days.

### What is in the artifacts

The repository is public, and so is the artifact of a run. All secrets of a run
(passwords, tokens, keys) are random test data that lives only as long as its
stack, which is gone when the job ends; still they should not be lying around.

- `go-test.log`, `stack.log`, `known-issues.md`, `summary.md`: no passwords,
  tokens, cookies or one-time codes. The tests never print a secret; the logs
  of the runs were searched for them in review and held none.
- `screenshots/`: what the pages show. The password fields show dots.
- `traces/`: a Playwright trace records everything the browser did, including
  the passwords typed into the login forms, a one-time code and the session
  cookies. Therefore a trace is written **only for a test that failed**, and
  before it is saved the values of the secrets of this run (the files in the
  secrets directory, the one-time codes the tests computed, the cookie values
  of the browser) are replaced by `[redacted]` in it (`redact_test.go`). A
  trace that cannot be redacted is dropped. What is not blanked: anything the
  apps themselves put on a page or in a response, such as the CSRF tokens of forms (MCPortal issues one
  per session, not a one-time token); they are worthless after the run, like the stack.

## Scenarios

| # | File | What it checks |
|---|---|---|
| 0 | `s01_unlock_test.go` | Smoke test of the stack |
| 1 | `s01_unlock_test.go` | A locked call asks for approval; the approver sees code, bot and arguments; a single-call grant and a time window work |
| 2 | `s02_once_test.go` | A single-call grant works exactly once, only for that bot and only for those arguments |
| 3 | `s03_deny_test.go`, `a0_slow_test.go` | Denial starts the cooldown and it ends; an expired request grants nothing, not even when it is approved afterwards |
| 4 | `s04_failures_test.go` | M1: a single-call grant survives a failed connect (#390); M2: arguments over 8 KiB are not approved blind (#391) |
| 5 | `s05_disable_test.go` | A1: an open approval of a disabled action can no longer be run (#388) |
| 6 | `s06_login_test.go` | Login of approk: wrong password, second factor, throttling; A3/A5 (#392) |
| 7 | `s07_callback_test.go` | A callback with a wrong, malformed, stale or future signature is refused |
| 8 | `s08_ui_test.go` | Approval with the keyboard (desktop) and with a tap (390 px); axe-core, sideways scrolling, touch targets, console errors on the pages of both apps in light and dark theme; screenshots and traces |
| 9 | `s09_files_test.go` | File links: an uploaded file goes through a locked call; the approver sees its hash and size, the tool gets its base64 (skipped for versions without `create_upload`) |

The three slow scenarios (expiry of a request, 30 min 20 s; end of the cooldown,
2 min 15 s; end of a one-minute time window) run in parallel with the others.
Each also looks half-way (the request is still the same and pending, the
cooldown still holds, the window still works), so a time that is too short
shows. The whole suite takes about 33 minutes; `E2E_FAST=1` leaves them out.

### Known issues

A scenario for a finding that has a ticket asserts the behaviour the ticket
asks for. While the version under test still shows the bug, the scenario is not
a failure: it is listed in `known-issues.md` (job summary and the issue of a
red run). When the fix is in, the scenario passes and the report says so in a
paragraph of its own above the table (job summary, the issue of a red run and a
notice annotation on the run page, since a green run opens no issue): then the
marker (`knownIssue(...)` in the test) can go. `E2E_STRICT_KNOWN=1` (input
`strict_known`) fails the run for them as well.

### The second factor

approk needs no test mode for it: the test enables the second factor of the admin
through the API (`POST /api/v1/me/totp` with the password, `.../confirm`) and
computes the codes itself. The secret stays in the secrets directory of the run.

## Running it on your machine

Needs Docker with Compose, Go, Node, curl, jq and openssl (`jq` is used by
`scripts/resolve-image.sh`, `openssl` by `scripts/prepare.sh`).

```sh
cd e2e
export MCPORTAL_IMAGE=ghcr.io/wackearl/mcportal@sha256:...   # or any local image
export APPROK_IMAGE=ghcr.io/wackearl/approk@sha256:...
export E2E_SECRETS=$PWD/secrets                              # git-ignored
scripts/up.sh
( cd axe && npm ci --ignore-scripts )
go run github.com/mxschmitt/playwright-go/cmd/playwright install chromium
E2E_FAST=1 go test -count=1 -v -timeout 60m ./...
docker compose down --volumes
```

`scripts/resolve-image.sh mcportal` prints the newest version and its digest.
Run the tests against a fresh stack: the second factor of the admin, the
limits of the login and the denial cooldowns are state that an earlier run
leaves behind. The secrets are random test data, written world-readable
(`0644`) because the containers run as different users; do not run the stack on
a machine other people use.

Environment of the tests: `E2E_SECRETS` (required), `E2E_APPROK_URL`,
`E2E_MCPORTAL_URL`, `E2E_DUMMY_URL` (default `http://127.0.0.1:8081`, `:8080`,
`:8082`), `E2E_ARTIFACTS` (default `artifacts`), `E2E_FAST`,
`E2E_STRICT_KNOWN`, `E2E_BROWSER=0` (no browser scenarios).

## What is where

- `compose.yaml`, `approk/`, `mcportal/`: the stack and its configuration
  (users, bots and actions are provisioned from files).
- `cmd/dummymcp/`: the dummy MCP server (a locked `echo`, an open `ping`, a
  switch to make it fail).
- `scripts/prepare.sh`: random secrets for one run. `scripts/up.sh`: starts approk first (it makes the signing
  secret of the callbacks), then MCPortal.
- `axe/`: axe-core, pinned by its lock file, for the accessibility checks.
