# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- `rateLimit`: a call limit per tool, set on a server: `"rateLimit": {"send_mail": {"calls": 3, "perMinutes": 60}}` allows each bot at most 3 calls of `send_mail` of that server in any 60 minutes (calls 1–1000, perMinutes 1–10080). It keeps a loop or a faulty bot from doing harm in bulk, for example sending a thousand mails. Off by default: without `rateLimit` nothing changes. The tools are named exactly (no patterns), and the counter is per bot, server and tool (a sliding window; the calls of one bot never count against another). A call over the limit is refused with the new error code `rate_limited`, a message that names the tool, the server, the limit and the seconds until it may call again (never an argument value) and `retryAfterSeconds` in the structured content; it is counted in `mcportal_tool_calls_total` with `outcome="rate_limited"` and does not wake the server. The limit comes after the bot's server list, the tool filter and the argument check (a tool hidden from the bot, an unknown tool and arguments that do not fit say nothing about the limit and use no call) and before the unlock gate (a call over the limit creates no unlock request and uses no approval; a call that the gate refuses is given back, so waiting for an approval costs no call). Every call that is forwarded counts, whatever the server answers; that includes a call that fails with `server_down` or `wake_timeout` because the tool was never reached, so a server that is down empties the budget of a bot that keeps trying (deliberate: the call may have had its effect, and it keeps a retry loop in check; a restart of MCPortal resets the counters). The tool name in `rateLimit` is matched exactly: a misspelt name leaves the real tool without a limit. Fail closed: a mistake in `rateLimit` (unknown field, missing or out-of-range number, empty object, a tool listed twice, a pattern, or a misspelt field name such as `ratelimit` or `rate_limit`) puts that server out of service with a message that names the problem and no value. A config reload applies a change at once without restarting the server and keeps the counters (the new limit is applied to the calls already counted); the counters are in memory, so a restart of MCPortal resets them. See [docs/SPEC.md](docs/SPEC.md#129-call-limit-per-tool-in-v11).
- A default `mcp.json`: when the config file (`MCPORTAL_CONFIG`, `/config/mcp.json` in the image) does not exist or is empty (0 bytes, or only spaces and line breaks), `mcportal serve` writes the example configuration to it and logs the path, the action, the mode and the size. A file with any content is never touched, however broken it is, and `validate`, `doctor` and the other commands never write it. The content is exactly `examples/mcp.json`, embedded into the binary, so the image carries the file of the repository (a test compares both, and one checks that the Docker build keeps `examples/`). The file is written atomically (a synced temporary file in the same directory, hard-linked or renamed into place), with mode 0600 as `serve` and `doctor` ask for. A file that is missing is created with a hard link, which never replaces a file that appeared meanwhile; an empty file is checked again right before it is replaced, which leaves a window of a few microseconds. An empty file that is a mounted single file and cannot be replaced is filled in place (truncated, then written in one write, not atomic) and keeps its mode. A config that was emptied by accident is replaced like a new one: the example servers start instead of the start failing, and the log says so. The parent directory is not created; a read-only mount or a directory that root cannot write is only a warning, and the start then fails with the usual "read config" error. In a container, mount a directory or a volume at `/config` (see [docs/deployment.md](docs/deployment.md#default-mcpjson)); a single `./mcp.json` that does not exist makes Docker create a directory, which MCPortal leaves alone.
- `bots.<name>.tools`: a tool filter per bot and server, on top of the server list `servers`: `"tools": {"mail": {"allowTools": ["list_*"], "denyTools": ["list_secrets"]}}`. A tool is visible to the bot only if the server's own `allowTools`/`denyTools` and the bot's filter both allow it (the filter can only narrow). A hidden tool does not exist for the bot: it is missing from `list_tools` and the `toolCount` of `list_servers`, `get_tool_schema`, `call_tool` and `request_unlock` answer `unknown_tool` (before a server is woken, a schema is checked or a request is created), suggestions ("did you mean") come only from visible tools, and `lockedTools` and `unlockedTools` name only unlock patterns and windows of visible tools. Fail closed: a mistake in `tools` (unknown field, a pattern that is neither a name nor `prefix*`, an empty list, an entry without a rule, a server or field listed twice, a server that is not in `servers`, which is nearly always a typo) puts the bot out of service like any broken entry of `bots`, with a warning that names the problem and no values. Hot reload applies it to the next request.
- `request_unlock` for a tool that the server's `allowTools`/`denyTools` hide from the bot now answers `unknown_tool` like `call_tool` does (it used to create a request for it), and `lockedTools` of `list_servers` no longer names the unlock patterns of tools that the server itself hides from the bot (nor any while the tools are not known yet).
- `request_unlock` takes the optional `reason`: one line of text (at most 200 characters, no control characters) on what the bot needs the unlock for. The operator reads it on the password page (row "Reason", marked "written by the bot") and in the approk run's reason. The text comes from a model and is not trusted: it is HTML-escaped, invisible and direction-changing characters are written out, backslash and double quote are masked in the approk reason (the text cannot end its quotation), and it takes no part in the decision. A reason that is too long, has a line break or is not a string is refused with `invalid_arguments` (the answer does not repeat it). A request that is already open keeps its reason. The audit log, the logs, the events and `mcportal unlock list` do not carry it. The database gets the column `unlock_requests.reason` (migration 7); requests made before have none.
- An unknown tool name in `call_tool` and `get_tool_schema` now answers with up to three similar names ("did you mean ..."), for example after a typo or different separators. The names come only from the tools the bot may see: tools hidden by `allowTools`/`denyTools` are never offered, so the error reveals nothing `list_tools` does not. A server whose tools are not yet known (sleeping, never started) gives no suggestions; the call is not delayed or woken for it. A name longer than 128 characters (no tool name can be) gets no suggestions, and a tool is offered for a longer input that merely contains its name only if the name is at least half of what was typed (`env` is not offered for `get_environment`). A name that differs only in upper/lower case (`Send_Mail` for `send_mail`) is offered first. The error shows at most the first 128 bytes of the typed name (cut with `…`), so a huge name does not blow up the answer or the log. The same goes for the server name in the "unknown server" answer and in the log entry of a failed meta-tool call (128 bytes, cut with `…`), and the upstream error text in that log entry is cut to 500 characters.
- `call_tool` checks the arguments against the tool's `inputSchema` before it forwards the call. A call that does not fit is refused with `invalid_arguments` and a message that names the problem and points to `get_tool_schema`. The check runs after the tool filter and before the unlock gate: it never tells a bot anything about a tool it may not see, and a call that does not fit never uses up a single-call approval. A tool whose schema cannot be used is let through (and noted in the log); this includes a schema whose `$schema` names a JSON Schema version other than draft-07 or 2020-12 (draft-04, 2019-09, ...), which the validator cannot apply. The check only runs once the server's tools are known: for a server whose tools are not known yet (it has not been up) there is no schema check, and waking a sleeping server is not changed. The message names the rule and where it was broken, never a value of the arguments.

- Event receivers take the optional `headers`: fixed request headers for endpoints that accept only `Authorization: Bearer <key>` and do not verify `X-Mcportal-Signature` (for example the webhook trigger of a bot platform): `"headers": {"Authorization": "Bearer ${HOMEY_WEBHOOK_KEY}"}`. Values may use `${VAR}`; the signature headers are sent in addition. At most 8 headers; names are HTTP tokens, not case-sensitive, not listed twice; every `X-Mcportal-*`, `Content-Type`, `Content-Length`, `Host`, `User-Agent` and the connection-framing headers (`Transfer-Encoding`, `Connection`, `Keep-Alive`, `Upgrade`, `TE`, `Trailer`, `Expect`) cannot be overridden; a value is non-empty, at most 4096 bytes, has no control characters (no CR/LF) and no leading or trailing space. A bad entry switches only that receiver off with a warning that names the problem, never a value. The values are secrets: they never reach a log line, a warning, an error, a metric, the status page or the audit log. A reload that changes them replaces the receiver. Without `headers` nothing changes.

- `unlock.lockUnlessReadOnly`: an option (off by default, per server) that also locks every tool the server does not report with `readOnlyHint: true`: `"unlock": {"lockUnlessReadOnly": true}`, or together with patterns, `{"tools": ["delete_*"], "lockUnlessReadOnly": true}` (both apply). Without `tools` the option is the whole rule (`tools` then defaults to none, not `["*"]`). A tool without annotations, with `readOnlyHint: false`, with `readOnlyHint: true` and `destructiveHint: true` together (contradictory), or missing from the tool list counts as not read-only; a name that the server lists twice is read-only only if every entry says so. The annotations are the server's own claim, so they only lock more: a pattern of `tools` stays locked whatever the server claims, and a server whose tools are not known yet (never started) has every tool locked until its list is known; nothing is woken for the gate. `call_tool`, `list_tools` and `get_tool_schema` (`locked`), `request_unlock` and the operator's unlock in advance use the same decision, and `list_servers` shows `lockedUnlessReadOnly: true` for such a server. A wrong value (not `true`/`false`), an unknown field or `"tools": []` puts the server out of service. Without the option nothing changes for existing configurations. See [docs/SPEC.md](docs/SPEC.md#74-lock-by-annotation-lockunlessreadonly).

### Changed

- The example `mcp.json` (`examples/mcp.json`, also the default file above) lists four servers at exact versions, without secrets: `everything` (open, as before), `time` (open), `memory` (one graph shared by all bots; reading and adding open, `delete_*` locked through `unlock.tools`) and `fetch` (locked as a whole). The `files` server is gone from it, because it needs a `/files` mount that a new installation does not have; `examples/compose.yaml` no longer has the `mcportal-files` volume for it.
- Arguments that do not fit a tool's schema (a missing required field, a wrong type, an unknown property if the schema forbids them) used to reach the server and fail there; now they fail in MCPortal. Callers that relied on a server being lenient must send valid arguments.
- The running version is no longer shown in a footer on every page; the status page shows it. The navigation of the signed-in pages has a "Status" link instead (the short message pages, such as an unknown request, have no navigation); the "Unlock" link is now marked as the current page on the unlock pages.
- The approk light of the status page says what is wrong instead of "not reachable" for everything: "not reachable" is only a connection that fails or does not answer in time (now 10 s instead of 3 s); a redirect, an HTTP error, a page that is not approk's API or a TLS handshake that fails (wrong scheme, untrusted certificate) shows as "unexpected answer" with the HTTP status and a hint (for example to check the scheme in `MCPORTAL_APPROK_URL`), a rejected token or an unknown unlock action as "refused". The log has a warning when the status page finds the light red or its reason changed, and a line when it is back to normal (the light is read when the page is opened). A `200` answer without `summary.approval` is no longer taken as "approval not required", but as "unexpected answer".

## [1.0.3] - 2026-12-13

Feature release after 1.0.2: the running version in the footer, a status page with build information, readiness lights, the connection to approk, the webhook, a server overview and an update hint (on by default), and review fixes of the status page lights.

> **Upgrading from 1.0.2:** nothing to change. The update hint on the status page is on by default and asks the GitHub releases API at most every 6 hours; set MCPORTAL_UPDATE_CHECK=false to switch it off. There are no database migrations.

### Added

- Every page of the web interface shows the running version in a small footer link to the new status page.
- The status page (`/status`, behind the sign-in) shows the version, the commit, the build date and how long MCPortal has been running. A traffic light shows the two parts of `/readyz` (database, servers started), the connection to approk (a live read of the unlock action, kept for 30 seconds) and the webhook (on, with the time of the last callback, or off). A short server overview lists how many servers are running, sleeping or down, with their names. It shows no tokens, addresses or paths.
- Update hint: the status page tells when a newer stable release exists on GitHub. It is on by default. MCPortal asks the GitHub releases API (`api.github.com`, no token) for the latest release at most every 6 hours, in the background and cached, so a page never waits for it; a failed lookup changes nothing. Set `MCPORTAL_UPDATE_CHECK=false` (also `0`, `no` or `off`) to switch it off; any other value stops the start with a message that names the setting.
- The release binaries and the container image carry the commit and its date (linker flags `main.commit` and `main.date`); a build from a Git checkout without them uses the build information of the Go toolchain.
- A browser check of the web interface (`internal/web/a11y`): the new page and the footer at 390 and 1280 px, and an axe-core run over the pages in the light and the dark theme, as the `a11y` job of the CI.

### Changed

- The approk light of the status page is refreshed in the background and cached. The page shows the last answer with its age, or "checking" until approk has answered for the first time, and never waits for approk.
- The lights of the status page show a sign next to the text (ok, warning, failed, off), and a warning has its own text: the approk light says "connected, approval not required" when the unlock action does not require an approval.
- The axe-core check also runs at 390 px on the status and servers pages.

## [1.0.2] - 2026-12-12

Patch release after 1.0.1: the servers page and the audit log are compact on narrow screens. How to verify the release: [docs/releasing.md](docs/releasing.md).

### Changed

- On narrow screens (phones), the servers page shows one compact card per server instead of one line per column: the name and the status on the first line, kind, uptime, tools, memory and CPU as small inline items, and the last error below in red if there is one. Values that are "-" are left out there. Wide screens keep the table. The full audit log is compact on narrow screens in the same way (time and event on the first line, actor, bot, server and tool as inline items, the detail below), and the recent activity on the unlock page puts time, actor and event on one line on narrow screens.

## [1.0.1] - 2026-12-12

Bugfix release after 1.0.0. A time-window unlock is now bound to bot, server and tool. It also stops a health-check flap of servers that answer the ping with an error, fixes `mcportal parity`, closes gaps around unlock approvals, limits, `GET /health` and retries, and keeps an approk callback that arrives before its run is recorded. How to verify the release: [docs/releasing.md](docs/releasing.md).

> **Upgrading:** the database migration ends every time window that was written without a tool (see below). Bots that hold one ask again; tell them to name the tool. Bots and scripts that call `request_unlock` without `tool`, and `mcportal unlock grant --bot … --server …` without `--tool`, now get an error.
>
> **With approk:** add the optional parameter `arguments` to the `mcportal-unlock` action (see [docs/approk.md](docs/approk.md#setup-in-approk) and `examples/approk/actions/mcportal-unlock.yaml`). Without it MCPortal still works and puts the arguments of a single call into the reason instead; it logs one warning. The arguments of a single call now reach approk (see the first entry under Changed).

### Changed

- **The approver in approk sees what a single call will run.** The run of a single-call request carries the canonical arguments of the call (the bytes that are hashed and shown on the password page, invisible and direction-changing characters written out as `\uXXXX`) in the new optional parameter `arguments`, and its reason names the call: `one call of <tool> on <server>`. Arguments that do not fit the parameter (8192 characters, so more than 8 KiB or more once invisible characters are written out) are not cut and not sent: the run says that they are too large to show. The arguments are display only; the grant stays bound to their hash, and MCPortal does not read the parameter back. approk keeps the parameters with the run, so a secret in an argument is visible there as well (see [docs/approk.md](docs/approk.md#what-approk-sees)). An action without the parameter is still accepted: the arguments then go into the reason and MCPortal logs one warning. Time windows carry no arguments.
- **A time window covers one tool.** A time-window unlock is bound to bot, server **and tool**. Until now it covered every locked tool of the server for that bot, whichever tool the request named; now a window for `send_mail` does not open `delete_mail`, which stays locked and creates a request of its own when it is called. `request_unlock` requires `tool` (a missing tool, a pattern such as `send_*` and a tool the server does not lock are refused with `invalid_arguments`), the unlock in advance on the password page and `mcportal unlock grant --bot BOT --server SERVER --tool TOOL --minutes N` need a tool as well, and a time-window request without a tool can no longer be approved. A bot that needs several tools asks for each of them; only one request per bot and server is open at a time, and `request_unlock` for another tool says which request is open. When the operator answers a single-call request with a time window, the window is for the tool of that request.
- `list_servers` lists the tools the calling bot holds a time window for as `unlockedTools` (`tool` and `unlockedUntil` each) instead of one `unlockedUntil` per server. `request_unlock` answers `granted` with the `tool` and its `unlockedUntil`.
- The approk run's `tool` parameter is the tool the window is for, and `mcportal unlock list` names it in its `TOOL` column.
- The request page says what a duration unlocks (the tool, for any arguments, and no other tool). When the arguments of a single-call request are too large to show, no duration is preselected any more: the operator has to choose one or deny.
- The events `unlock_granted`, `unlock_expired` and `unlock_revoked` carry `data.tool` for time windows too (so far only for single calls).
- **Migration 0006:** time windows written by an earlier version have no tool and are ended: they are deleted and, if still running, audited as `grant_ended` by `mcportal`. They are neither kept (that would keep the server-wide window the operator never approved for a tool) nor narrowed to a tool (that would be a guess), and a window without a tool never opens a call. Open requests for minutes without a tool end as `expired` and their approk run is cancelled. Single-call grants, windows and requests that name a tool are unchanged. The migration sends no events, because it runs before the server starts.
- The log line `unlock granted` for an approk approval now says how the approval arrived (`trigger=callback` or `trigger=polling`), the kind of grant (`kind=window` or `once`) and the tool.
- The `ping failed` log line carries the reason.

### Fixed

- A run in approk that succeeded without anybody approving it (the unlock action set to `approval: none`) unlocked the server, because MCPortal only looked at the state `succeeded`. It now grants only if the run carries an approval that a person gave (`approval.state` `approved` and an `approval.decided_by` of the form `user:…`); otherwise the request ends without a grant. `mcportal serve` also warns at start if the unlock action in approk does not require an approval.
- A time window that was granted before a reload with a lower `maxMinutes`, with `maxMinutes: 0` or without `unlock` settings kept working for its full length. The windows of every tool now end at most the new limit after they began (at once for 0 or without `unlock`); the gate checks this on every call, `list_servers` reports the limited end, and the sweeper applies it to the stored grants, with audit entries.
- `GET /health` with a bot token listed every server, also those that are not on the bot's access list (`bots`), which `/hub` hides. It now lists only the servers the bot may use.
- A read-only tool was sent a second time after a connection loss although the operator had approved exactly one call. A call that used up a single-call grant is now never sent twice and the bot gets the interrupted-call error. Calls inside a time window and calls to open tools keep the retry for tools that declare `readOnlyHint`.
- A server that answers the health ping with a JSON-RPC error (for example `-32601` because it implements no ping) was reported as down every two minutes. Any JSON-RPC error answer now counts as alive; a timeout, a transport error and the codes for a lost connection or session (`-32000`, `-32001`) still count as a failure. `server/discover` is only used on sessions negotiated at protocol 2026-07-28 or later; on older ones the SDK's own `-32601` for it was counted as a failed ping.
- `mcportal parity` sent `arguments: null` to the meta-tools without arguments (`list_servers`), which a hub rejects as "expected record, received null"; it now sends an empty object.
- A callback from approk that arrived before MCPortal had recorded the run it names (the run ID only exists once approk has answered the request) was ignored with "approval for an unknown run ignored", and an approval or denial in it was only noticed at the next poll. Such a run is now remembered for a minute (at most 128 runs) and read back as soon as it is recorded. Nothing is decided by the callback itself: the outcome still comes from approk and is checked against MCPortal's own record, and the signature check and the replay protection are unchanged.

## [1.0.0] - 2026-12-12

First stable release. Compared with rc6 it brings the approval deadline to approk, a one-time notice after a denial and a few fixes found in a live test. How to verify the release: [docs/releasing.md](docs/releasing.md).

> **Upgrading from rc6:** there is no database migration and nothing in your configuration has to change. The approk binding is tested against approk v1.0.0. approk's `approvals.ttl` has to be at least 10 minutes (the default is 24 hours), because MCPortal now asks for its request's validity as the approval deadline.

### Added

- approk runs carry `approval_ttl`, the time the unlock request has left (10 minutes for a new request). The approval in approk now ends together with the request, and approk's approval page shows MCPortal's deadline instead of approk's default of 24 hours.
- `denied`: the first call of a bot to a tool after the denial cooldown, within an hour of the denial, gets the error code `denied` once, with the time of the denial, instead of silently creating a new request; the next call creates one. A bot that already got `deny_cooldown` for that tool is not told again. The notice is kept in memory (bounded, an hour per entry).
- `mcportal doctor` warns when `MCPORTAL_PUBLIC_URL` is not set (the sign-in cookie is then Secure, so signing in over plain http:// fails, and bots get no link to their request) or points at `localhost`, `127.0.0.1` or `::1` (the links then only open on the MCPortal host).
- `GET /` redirects to the unlock page (`/unlock`, and from there to the login) instead of answering 404.

### Fixed

- A sign-in whose cookie the browser did not send back now says "Sign-in cookie missing" with the likely cause, and logs a warning, instead of "Form expired".
- The page of a decided request said that its arguments were too large to show (for example "2 bytes") although they had only been dropped after the decision; it now says that they are no longer kept.
- The `wake_server` row in the specification now names `cpuPercent` and explains why it is absent right after a start (there is no earlier reading of the new process yet).

## [1.0.0-rc6] - 2026-12-12

Sixth release candidate: a servers page with CPU and memory per server, stdio servers from fixed and locked packages, startup provisioning of the operator password and the bots' tokens from files, a Compose example with approk, and fixes in the metrics and the status answers. How to verify the release: [docs/releasing.md](docs/releasing.md).

> **Upgrading from rc5:** there is no database migration and nothing in your configuration has to change. The image has a new volume `/packages` (root, mode 0755) for servers that use `package`; mount a volume there to keep installed packages across container re-creations. The approk binding is tested against approk v1.0.0-rc9, which no longer accepts the plain `APPROK_BOOTSTRAP_PASSWORD`.

### Added

- Servers page: `/servers`, behind the operator login, lists every configured server with its name, kind, status, uptime, memory, CPU use, number of tools and last error. It refreshes itself every few seconds like the unlock overview and says so when no server is configured. The header of the signed-in pages links to Servers and Unlock. Screenshots in light and dark are in the README.
- CPU per server: `cpuPercent` is the CPU use of a running stdio server's process tree since the previous status request, in percent of one core, in `list_servers`, in the answer of `wake_server`, in `GET /health` with a bot token and in `/metrics` as `mcportal_server_cpu_percent{server}`. It is absent on the first request, after a restart of the server and where memory is absent.
- Memory per server: the status shows `memoryBytes`, the resident memory of the process tree of a running stdio server in bytes (the server and its descendants, including members of its process group whose parent exited), read from `/proc` on Linux only when the status is asked for. It is in `list_servers`, in the answer of `wake_server`, in `GET /health` with a bot token and in `/metrics` as `mcportal_server_memory_bytes{server}`. It is absent for HTTP and docker servers, for servers that are not running and where `/proc` cannot be read.
- Fixed packages: a stdio server can be started from a package that MCPortal installs once, at an exact version, instead of fetching it with `npx` or `uvx` at every start. `"package": "npm:<name>@<version>"` or `"package": "pypi:<name>==<version>"` replaces `command`; `bin` picks the executable of a package that has several and `python` the interpreter of a PyPI package. The version must be exact (a range, `latest` or no version is a config error). The executable (the `bin` of the package's `package.json`, the console script of the virtual environment, a script or a native binary) is started directly: no `npx`, `uvx`, `npm` or `uv` process in front of the server, and no network at a start. Servers with the same package share one install, and several versions of a package can be installed side by side.
- A lock file (`MCPORTAL_PACKAGES_LOCK`, default `lock.json` in the new `MCPORTAL_PACKAGES` directory, `/packages` in the image) records the whole dependency tree of each package with the hashes of all files (npm: the `package-lock.json`; PyPI: requirements resolved for all platforms with hashes). The first install records it, every later install, also on another host, installs exactly that tree, verifies every hash and refuses a different result. A lock file that was edited by hand is refused. Installs run as the servers' UID in the background at start and after a reload, one after the other (the files belong to that UID, because MCPortal in the image has no capability to chown; the `/packages` volume itself is root-owned and not writable for the servers). A start waits for its install within the start budget; an install that takes longer carries on.
- `mcportal packages install|list|prune` installs ahead of time (an image build, a deployment), shows the state and removes install directories that no server uses. `mcportal update [--install] [server...]` shows the newest stable versions next to the configured ones with the line to change, and installs the new version next to the old one with `--install`; the old version stays for going back. The config file is never changed.
- The image has a volume `/packages` (root, mode 0755), and the Python 3.12 and 3.13 in it come with their standard library compiled. `mcportal doctor` checks the packages directory.
- Startup provisioning: `mcportal serve` can create the operator password and the bots' tokens from files, so that secrets can be handed to a container (for example as container secrets) without running a command in it or copying a value out of it. `MCPORTAL_OPERATOR_PASSWORD_FILE` names a file with the operator password, and `provision.bots.<bot>.tokenFile` in `mcp.json` a file with the token of a bot. It only ever creates: an existing password or bot is left alone (`already set, skipping` at info level), also when the file holds another value, and a revoked bot is not enabled again; change credentials with `mcportal passwd` and `mcportal token rotate`. A second start changes nothing. All files are checked before anything is created; a file that is missing, empty, whitespace only, has several lines, or is no valid password or token stops the start with exit code 1. The values are never logged, printed or part of an error. See [docs/deployment.md](docs/deployment.md#provisioning-from-files).
- A secret file that every user can read, or that the stdio servers' UID or GID can read, gives a warning (mode `0400` is the hint). `mcportal validate` and `mcportal doctor` check the files too: a missing or unusable file is an error (exit code 1), a readable one a warning, and neither shows content.

### Fixed

- Metrics: a gauge function that returns more than 1,000 samples writes 1,000 of them (the same ones on every scrape, ordered by label values) and counts the samples it leaves out in `metrics_series_dropped_total`, once per dropped sample and scrape, as the other metrics do.
- Metrics: `mcportal_event_deliveries_total` also counts deliveries that finished before the metrics were created, for example the `server_down` event of an HTTP server that cannot be reached at start. They were lost because the supervisor and the unlock service start before the metrics counter exists.
- CPU per server: `cpuPercent` is no longer missing from the answers of `wake_server` and `sleep_server`. These requests looked the server up first, and that lookup took a CPU sample, so the reading for the answer came less than half a second later and had no value. Lookups that only check a server or label a call no longer take CPU samples.
- CPU per server: a status request for one server (`wake_server`, `sleep_server`) no longer makes the other servers forget their previous CPU sample, so their `cpuPercent` is not missing from the next `list_servers`, `/health` or scrape.

### Documentation

- Animated demo in the README, below the badges: a bot calls an open server and then a locked one, the unlock request appears in the web UI, the operator approves it, and the repeated call goes through and wakes the server. A panel next to the web UI shows the bot's calls and answers. Light and dark versions are in `docs/assets/demo.gif` and `docs/assets/demo-dark.gif`; `contrib/demo/record-demo.sh` records them again from a local MCPortal with two demo servers.
- Internal design notes removed from the documentation: the logo design remarks in `docs/SPEC.md` and `assets/README.md`, the approval status and the list of decisions in `docs/SPEC.md`, the component size estimates and build order, and notes addressed to the implementer ("sketch; check the syntax before building", "details decided during implementation", "as with approk"), and the internal documentation rule (roles instead of names) in the repository line of `docs/SPEC.md`. The specification now describes only the behaviour of MCPortal.
- Docker Compose example of MCPortal and approk together in [`examples/approk/`](examples/approk), with a walkthrough in [docs/approk.md](docs/approk.md#run-both-with-docker-compose): both services on one network, secrets as files, the unlock action and the optional signed callbacks. A test loads the example's `mcp.json` and environment with the project's loaders and checks that the action file matches the one in the documentation.
- Mentions of approk that only compared MCPortal with it now describe MCPortal's own behaviour, for example the signature format of the signed events and the health probes.
- The Compose walkthrough says that the image tags have no leading `v` (`1.0.0-rc9`, not `v1.0.0-rc9`), and the paragraph on accounts from files names the releases that contain the feature.

### Tests

- Servers page: login required for the page and its live fragment, the rows with status, uptime, memory, CPU, tools and last error, escaping of the last error, the empty state, the navigation and the formatting of uptime and memory. CPU: the CPU time sum of a process tree and the percentage between samples on a made-up `/proc`.
- Memory per server: the sum over a made-up `/proc` (children, grandchildren, reparented members of the process group, a descendant in its own group, unrelated processes, names with spaces and parentheses), a real process, the supervisor with a real stdio child (shown while it runs, absent while it sleeps and for HTTP servers), `list_servers`, `wake_server` and `sleep_server`, and `/health` and `/metrics` through `serve`.
- Fixed packages: table tests for the package syntax (exact versions only, scoped names, ranges, tags and injection attempts refused), the config fields and their errors, the start hash of servers without a package (unchanged), the installer with fake `npm` and `uv` runners (install once, one install for concurrent callers, install from the lock, a result that differs from the lock, a hand-edited lock, a lost lock entry, an interrupted install, a caller that gives up while the install carries on, cancellation at shutdown), the choice of the executable (npm `bin`, console scripts, scripts, native binaries, plain JavaScript), the hand-over to root, `prune`, the connector (the executable runs, `args` follow it, an install longer than the start budget) and, with a fake `npm` script, `serve` (a package server answers calls, installs before the first call) and the commands. The container test installs a PyPI and an npm package in the image and checks that the servers run as the packages' own executables under the servers' UID and that `/packages` is read-only for them.
- Table-driven tests for the secret files (trailing newline, empty, whitespace, several lines, size, missing, directory, relative path, symlink, permissions), for provisioning (idempotence on a second run, no overwrite of an existing password or bot, revoked bots, all-or-nothing, the same token for two bots), the config block, the store methods, `validate`, `doctor` and a real `serve` start, and a test that no secret value or token prefix appears in any log line, error or warning.
- The approk contract test hands the bootstrap password to approk as a file (`APPROK_BOOTSTRAP_PASSWORD_FILE`) and runs against approk v1.0.0-rc9 in CI (amd64 and arm64, pinned by checksum). The replay test waits until approk has sent all callbacks of the run and MCPortal has handled them before it counts read-backs, so a late `run_finished` callback is no longer mistaken for the replay.

## [1.0.0-rc5] - 2026-12-11

Fifth release candidate: a polish round. The overview refreshes itself, every command answers `--help`, the config file permissions are checked, and the documentation is up to date. Please report what you find. How to verify the release: [docs/releasing.md](docs/releasing.md).

### Added

- The overview page of the web UI refreshes itself every few seconds (open requests, grants and activity), pauses while the tab is hidden, announces new requests to screen readers and shows a notice when the session has ended. The page still works without JavaScript, and the refresh does not keep an idle session alive.
- `mcportal <command> --help` (and `mcportal help <command>`) prints the flags, exit codes and usage of each command to stdout and exits with 0. Before, `serve --help` started the server and `doctor --help` printed a bare usage with exit code 2.
- A warning at start of `mcportal serve`, in `mcportal validate` and in `mcportal doctor` when the config file can be read by every user (for example mode 0444 or 0644), read or changed by the stdio servers' UID or GID: the servers could read the secrets of all other servers or change the configuration. It is only a warning; the hint is mode 0600, owned by root.
- Documentation: the Docker sandbox needs an image that works as a non-root user. An image built as root with private files (for example a virtual environment with mode 0700) fails with "permission denied"; check images with the probe image first.
- Documentation: upgrade and backup (what to copy, in which order, and that a database written by a newer MCPortal is refused), the exit codes of `mcportal validate`, `MCPORTAL_CHILD_UID`/`MCPORTAL_CHILD_GID` in the settings table with the startup warning when they are missing.

### Changed

- Web UI: "Log out" and "Log in" became "Sign out" and "Sign in", empty lists say what they are waiting for instead of "None.", and animations respect `prefers-reduced-motion`.
- `mcportal serve` and `mcportal healthcheck` refuse arguments with exit code 2 instead of ignoring them.
- Documentation: examples and guides no longer name an old release candidate, internal work package numbers are gone from the specification, and "MCP hub" as a general term became "MCP gateway".
- CI: a new push to a pull request cancels the runs of the older commit (CI and CodeQL).

### Tests

- More tests for the store (bots, tokens, audit log, requests, sweeping, and errors of a closed database), the command line (`--help`, settings, `/health`, the start log, metrics) and the process hardening (its error paths).

## [1.0.0-rc4] - 2026-12-11

Fourth release candidate: event receivers can be filtered by bot and server, so a bot can be woken by its own unlocks. Please report what you find. How to verify the release: [docs/releasing.md](docs/releasing.md).

### Added

- Event receivers take the optional filters `bots` and `servers`: a receiver gets an event only when `data.bot` and `data.server` are in the lists (exact names, absent means all, combined with `events` by "and"). A bot can now be woken by its own unlocks only: `{"events": ["unlock_granted"], "bots": ["alpha"]}`. Events without the field do not match a filter on it (`bots` never matches `server_down` and `server_up`). A bad filter (empty, invalid or duplicated name, or `bots` together with server events only) switches only that receiver off with a warning; a server that does not exist only warns. A reload applies changed filters.
- Documentation: a worked example for waking a bot through a webhook endpoint with a Stripe-style signature (`docs/deployment.md`), and a test that pins the signature format with a known vector.

### Fixed

- The approk contract test no longer fails now and then when a parallel test takes the address between picking it and approk's bind: approk is started again on another address, and a `/readyz` answer only counts when approk stayed up after it logged that it listens.

## [1.0.0-rc3] - 2026-12-11

Third release candidate, with the low findings of the rc2 retest fixed. Please report what you find. How to verify the release: [docs/releasing.md](docs/releasing.md).

### Fixed

- Tool arguments whose object keys differ only in case (`{"path": …, "Path": …}`) are refused with `invalid_arguments`. Go's JSON decoding matches keys to struct fields without regard to case and takes the last one, while other parsers take the exact key.
- `serve` warns at startup when `MCPORTAL_CHILD_UID/GID` are not set and MCPortal does not run as root. Before, only `mcportal doctor` warned in that case.
- A `401` from approk when cancelling a run is reported as rejected credentials (wrong, revoked or expired token), not as a missing cancel right, and the cancel is retried.
- `mcportal validate` reports a docker server without `MCPORTAL_DOCKER_SANDBOX_URL` (and a server with `wake` without `MCPORTAL_DOCKER_URL`) as an error instead of `ok`.
- A database whose schema is newer than this MCPortal knows is refused at start instead of being opened.

## [1.0.0-rc2] - 2026-12-11

Second release candidate, with the fixes from the first review of rc1, signed events, per-bot server lists, the Docker sandbox, metrics and a much larger test suite (the approk contract test now runs against a real approk, fuzz tests, upgrades from every earlier database version, arm64 tests). Please report what you find. How to verify the release: [docs/releasing.md](docs/releasing.md).

### Security

- Tool arguments are checked strictly and forwarded in their canonical form. Repeated object keys, invalid UTF-8 and unpaired surrogate escapes are refused (`invalid_arguments`), and trailing garbage such as `{} }` no longer passes. Before, the operator was shown and the hash was computed from a canonical form while the server received the raw bytes, so a server that resolves a repeated key differently ran something other than what was approved.
- Docker sandbox containers no longer run as the image's own user, which is often root: they run as `65534:65534` unless the server sets a numeric `"user"` (root is refused). They also get a CPU limit, one CPU unless `"cpus"` says otherwise.
- When MCPortal ends an unlock request itself (it expired, the operator decided on the password page or with the CLI, the bot's token was revoked), it cancels the run in approk. Before, the run stayed open, and an approval given later showed `succeeded` in approk although nothing was unlocked. Give the approk client the right: `approk client add mcportal --actions mcportal-unlock --cancel`. Without it MCPortal logs one warning and works as before.
- stdio servers that run under MCPortal's own UID (no `MCPORTAL_CHILD_UID`) could read MCPortal's environment, and with it the secrets used for `${VAR}`, through `/proc/<ppid>/environ`. MCPortal now makes itself non-dumpable before it starts the first child and does not start a child if that fails. The data and config files stay readable without the UID separation, so `mcportal doctor` keeps warning.

### Changed

- `/livez` and `/health` (without a token) answer `{"status":"ok"}` as JSON instead of the text `ok`; the status code is unchanged.

### Fixed

- A callback delivery that arrives twice at the same time is read back from approk once; the concurrent copy gets `503` and approk retries it, instead of both racing to grant.

### Added

- Signed events: optional webhook receivers in the `events` object of `mcp.json` get `server_down`, `server_up`, `unlock_granted`, `unlock_expired` and `unlock_revoked` as JSON, signed with HMAC-SHA256 over timestamp and body like the approk callbacks (`X-Mcportal-Signature`). Per-receiver timeout, bounded retries with backoff, a queue of 256 per receiver that never blocks a request, no redirects, and `mcportal_event_deliveries_total{receiver,outcome}` with metrics on. Off until a receiver is configured.
- Prometheus metrics on `/metrics`, off by default: set `MCPORTAL_METRICS_TOKEN` (Bearer token on the main address) or `MCPORTAL_METRICS_LISTEN` (a separate address). `mcportal_tool_calls_total{server,tool,outcome}`, `mcportal_tool_call_duration_seconds{server}`, `mcportal_server_status{server,status}` and `mcportal_build_info{version}`; no tokens, bot names or arguments, and made-up names count as `unknown`.
- `GET /readyz` (`200`, or `503` while the servers do not exist or the database does not answer), `GET /version` and `GET /healthz` (deprecated alias of `/livez`), like approk.
- Releases also publish the build provenance attestation as the asset `provenance.intoto.jsonl`, so it can be verified offline and OpenSSF Scorecard counts it.
- Per-bot server lists: the optional `bots` object in `mcp.json` limits which servers a bot sees and can call (`{"bots": {"researcher": {"servers": ["fetch"]}}}`). A bot with a list reaches only the listed servers, including none for an empty list; servers off the list look like they do not exist; a mistake in an entry closes everything for that bot; the lists reload with the file.
- README badges: test coverage (rendered by octocov in CI and stored on the `badges` branch), OpenSSF Scorecard and the container image on ghcr.io.
- Docker sandbox: `"type": "docker"` runs a stdio server in a locked-down container (image pinned by digest, no network by default, memory limit, read-only root, no capabilities, no mounts). MCPortal talks to Docker through its own socket proxy, `MCPORTAL_DOCKER_SANDBOX_URL` (`http://`, `https://` or `unix://`), separate from the one for container wake. `mcportal doctor` checks that proxy and warns if the stdio servers could reach it.

## [1.0.0-rc1] - 2026-12-11

First release candidate: MCPortal as a signed binary and a multi-arch container image (`linux/amd64`, `linux/arm64`) for test setups. Please report what you find. How to verify the release: [docs/releasing.md](docs/releasing.md).

### Changed

- README with screenshots, install and configuration guides; `examples/` with a Compose file and an `mcp.json`.
- Dependencies updated (`golang-jwt/jwt` 5.4.0, `jsonschema-go` 0.4.4, `golang.org/x/net` 0.65.0, `golang.org/x/oauth2` 0.38.0 and others).

### Fixed

- A connection that finished while MCPortal shut down was not always closed.

### Added

- Claude-style `mcp.json` with `${VAR}` substitution, strict validation and hot reload; `mcportal validate` lists config errors and warns about unpinned `npx`/`uvx` packages.
- stdio and Streamable HTTP upstreams with on-demand start, idle sleep, reconnects with backoff, clean process groups and stdio servers under their own UID/GID (`MCPORTAL_CHILD_UID`/`MCPORTAL_CHILD_GID`).
- The stateless `/hub` endpoint with the meta-tools `list_servers`, `list_tools`, `get_tool_schema`, `call_tool`, `wake_server`, `sleep_server`, `request_unlock` and `lock_server`, plus per-server tool filters.
- One Bearer token per bot (`mcportal token`), per-bot rate and concurrency limits, a login throttle per client address and `MCPORTAL_TRUSTED_PROXIES`.
- Locked servers: unlock requests, time-window and single-call grants bound to the bot, the server and (for a single call) the tool and its arguments; deny cooldown; audit log (`mcportal audit`); `mcportal unlock` as the emergency path.
- Approvals through approk: signed callbacks, the read-back of the run and polling; requests whose submission failed are submitted again.
- The password page `/unlock` with Argon2id, optional TOTP, sessions with CSRF protection, a strict CSP and a link for the bots (`unlockUrl`).
- `mcportal doctor` checks the separation of the stdio servers, the permissions of the data directory, the runtimes, the Docker socket proxy and the kernel hardening; `mcportal healthcheck` is the image's health check.
- `mcportal parity` compares another hub with MCPortal through their meta-tools (arguments, servers and locks, tools, read calls) for the migration checklist in `docs/migration.md`.
- Container wake: HTTP servers with `wake` start their containers through a Docker socket proxy (`MCPORTAL_DOCKER_URL`) on the first call and stop them after idle; containers that already ran are never stopped.
- The password page gets a new look with self-hosted fonts (Poppins for headings, DM Sans for text, JetBrains Mono for code) and a sun/moon theme toggle. The overview is shorter: open requests show code, bot, tool and time left; active unlocks show bot, server and time left; "Unlock in advance" is collapsed; recent activity lists the last 5 entries. The full audit log with all columns is on `/unlock/audit` (signed-in operators only, paged).
- Container image `ghcr.io/wackearl/mcportal` with Node.js, npm/npx, uv, CPython 3.12 and 3.13, git and tini; signed multi-arch releases with SBOMs and build provenance. Before anything is signed, the release checks that the pushed manifest has `linux/amd64` and `linux/arm64` (`contrib/check-platforms.sh`) and starts both images; pull requests run the same check against a throw-away registry.
- Community files: contributing guide, code of conduct, issue and pull request templates, Dependabot for Go modules, GitHub Actions and Docker.

[1.0.3]: https://github.com/WackEarl/MCPortal/releases/tag/v1.0.3
[1.0.2]: https://github.com/WackEarl/MCPortal/releases/tag/v1.0.2
[1.0.1]: https://github.com/WackEarl/MCPortal/releases/tag/v1.0.1
[1.0.0]: https://github.com/WackEarl/MCPortal/releases/tag/v1.0.0
[1.0.0-rc6]: https://github.com/WackEarl/MCPortal/releases/tag/v1.0.0-rc6
[1.0.0-rc5]: https://github.com/WackEarl/MCPortal/releases/tag/v1.0.0-rc5
[1.0.0-rc4]: https://github.com/WackEarl/MCPortal/releases/tag/v1.0.0-rc4
[1.0.0-rc3]: https://github.com/WackEarl/MCPortal/releases/tag/v1.0.0-rc3
[1.0.0-rc2]: https://github.com/WackEarl/MCPortal/releases/tag/v1.0.0-rc2
[1.0.0-rc1]: https://github.com/WackEarl/MCPortal/releases/tag/v1.0.0-rc1
