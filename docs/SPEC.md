# MCPortal – Specification v1

---

## 1. Goal and scope

**What MCPortal is:** An MCP gateway written in Go. One binary bundles many MCP servers (stdio and HTTP) behind **one** endpoint `/hub`, with meta-tools, on-demand start/sleep, tool filters and locked servers (unlock). It works together with **approk**, which then handles unlock approvals, but MCPortal also works **standalone** (its own password page, admin CLI).

**Design principles:**
- The meaning of the meta-tools is stable; wording and format are chosen for clarity.
- **Config:** MCPortal reads a Claude-style `mcp.json` (`mcpServers`). Features that are not supported do not work, but say so clearly.
- **Authentication:** fixed Bearer token **per bot**, no OAuth server.
- **Unlock approvals through approk without changes to approk** (generic action `mcportal-unlock`).
- **Latest stable versions:** Go 1.27.5, MCP go-sdk v1.9.1, `modernc.org/sqlite`, golangci-lint 2.16.0, current base images and Actions.
- **Repository:** `WackEarl/MCPortal`, MIT license, cross-linked with approk. The logo, icon, favicons, README banner and social preview (light and dark versions) are in `assets/`.

**Non-goals for v1:** OAuth server for clients, upstream OAuth, elicitation/subscriptions, per-server endpoints `/<name>/mcp`, `--stdio` mode, `type: sse`, container wake or sandbox for multi-stage container chains (see 12 and 13).

---

## 2. Architecture (packages)

Module `github.com/WackEarl/mcportal`, one binary `mcportal` (subcommands in 9.4). Interfaces are defined at the consumer; constructors return concrete types.

| Package | Purpose |
|---|---|
| `cmd/mcportal` | main, subcommands, signal/shutdown wiring |
| `internal/config` | read, validate and reload `mcp.json`, `${VAR}` substitution; settings from env |
| `internal/store` | SQLite (WAL), embedded migrations, repositories |
| `internal/supervisor` | per-server lifecycle (actor), states, ping, backoff, on-demand, tool snapshot |
| `internal/upstream` | transports: stdio (`os/exec`, process group), Streamable HTTP with fixed headers; Docker transport (12.2) |
| `internal/toolfilter` | `allowTools`/`denyTools` (exact or `prefix*`) |
| `internal/hub` | `/hub` MCP server, the 8 meta-tools, error mapping |
| `internal/auth` | Bearer clients, operator password (Argon2id), TOTP, sessions, rate limits |
| `internal/unlock` | requests, codes, grants, gate, sweeper, audit |
| `internal/approk` | `Approver` interface, approk client, reconcile, callback receiver |
| `internal/web` | `/login`, `/unlock`, callback and health handlers, `html/template` |
| `internal/dockerctl` | client for the Docker socket proxy (container wake, sandbox) |
| `internal/procmem` | resident memory of a process tree from `/proc` (12.8) |
| `internal/packages` | fixed packages of stdio servers: install once at an exact version from a lock file, find the executable (12.7) |
| `internal/provision` | startup provisioning: the operator password and bot tokens from files (12.6) |
| `internal/events` | signed webhook events: dispatcher, per-receiver queue, retries, signing (standard library only, 12.5) |
| `internal/secretscan` | finds what looks like a secret (tokens, keys, passwords in URLs) in JSON, reports kind and position, never the value (standard library only, 12.11) |
| `internal/argrules` | unlock rules on the arguments of a call: JSON-pointer conditions, path canonicalisation, bounded cost (standard library only, 12.12) |
| `internal/secretbox` | encryption of the TOTP secret etc. |

**Context tree:** `main` → `signal.NotifyContext`; from it a supervisor context; from it one runtime context per server (cancelled on removal/stop); per call a derived context with a timeout. `context.Context` is always the first parameter and never stored in a struct. Background work (wake, pre-warm, reconcile) belongs to the supervisor context or uses `context.WithoutCancel` plus its own timeout, so that a cancelled request cannot leave a half-finished wake. Authentication info (bot name) lives in the context as a request-scoped value (the only allowed context-value use).

**Error strategy:** sentinels `ErrUnknownServer`, `ErrUnknownTool`, `ErrServerDown`, `ErrWakeTimeout`, `ErrLocked`, `ErrDenied`, `ErrNotAllowed`; typed errors (`*LockedError` with request ID and code) for `errors.As`. Wrapping with `%w`; **handle once**: lower layers return, only `internal/hub` and `internal/web` log or map to tool errors/HTTP status. At system boundaries (answers to bots) internal texts are not passed through.

**Concurrency:** one actor per server (one goroutine, commands via channel: wake, sleep, tick, reload, shutdown) serialises all state transitions; calls run in parallel on the held session. `singleflight` per server for wake. Every goroutine has a documented owner and end; `go test -race` is mandatory.

---

## 3. Config

### 3.1 Claude-style `mcp.json` (`mcpServers`)

File `MCPORTAL_CONFIG` (default `/config/mcp.json`), top level `mcpServers` and the optional `bots` (see 12.3), `events` (12.5) and `provision` (12.6). Supported fields per server:

| Field | Meaning |
|---|---|
| `command`, `args`, `env` | stdio server. The type is derived from `command`. |
| `type: "http"`, `url`, `headers` | Streamable HTTP upstream. Without `type` the type is derived from `url`. `headers` carries a fixed `Authorization`. |
| `allowTools`, `denyTools` | Patterns: exact or `prefix*`. Filtered tools are invisible (not in `list_tools`, `toolCount`) and are rejected with "unknown tool" **before** the server is woken. |
| `unlock` | `true` or `{tools: [...], maxMinutes, lockUnlessReadOnly, rules: [...]}`; default `tools: ["*"]`, `maxMinutes` 240, range 0–240, `lockUnlessReadOnly` off. With `lockUnlessReadOnly: true` and no `tools`, only tools that are not reported read-only are locked (7.4). `rules` lock a tool only for calls whose arguments match (12.12); without `tools` they are the whole rule. |
| `rateLimit` | Call limit per tool: `{"send_mail": {"calls": 3, "perMinutes": 60}}` (see 12.9). Off without it. Any mistake → `config_error`. |
| `pinTools` | `true` turns on tool pinning (see 12.10): only tool definitions that the operator approved reach a bot. Off without it (`false` and `null` are off). Any other value, or a misspelling of the field (`pintools`, `pin_tools`, `toolPinning`, ...) → `config_error`. |
| `secretScan` | Secret detection in the arguments of calls and in results (see 12.11): `true` (warn), `"warn"`, `"block"`, or `{"arguments": mode, "results": mode}` with `"off"`, `"warn"` or `"block"`. Off without it (`false` and `null` are off). Any other value, or a misspelling of the field (`secretscan`, `secret_scan`, `secretScanning`, ...) → `config_error`. |
| `idleMinutes` | Idle sleep per stdio server; otherwise `MCPORTAL_IDLE_MINUTES`, default 60. |
| `description` | Shown in `list_servers`. |
| `wake` | Container wake for HTTP servers: `containers` (1–8 names), `readyTimeoutSeconds` (1–600, default 120), `idleMinutes` (see 12.1). Unknown fields or a stdio server → `config_error`. |
| `package`, `bin`, `python` | stdio server started from a fixed, installed package instead of `command` (see 12.7). `package` is `npm:<name>@<version>` or `pypi:<name>==<version>`, always an exact version; `bin` names the executable when the package has several; `python` (`3.12`, `3.13`) the interpreter of a `pypi:` package. Exclusive with `command`; `args` and `env` apply as for any stdio server. |
| `type: "docker"`, `image`, `args`, `env`, `network`, `memory`, `user`, `cpus` | Docker sandbox: stdio server in a locked-down container (see 12.2). |

**Strict / fail-closed:** unknown fields inside `unlock` → the server is **not** served (`config_error`), so that a typo can never leave a server unlocked. Other unknown fields (`hub`, `oauth`, `keepAlive`, `subscriptions`, …): warning at load; for `oauth`/`type: sse`/`type: unix|tcp` additionally `config_error` for that one server (it is missing, the others run). Invalid JSON at top level: start aborts; on reload the old config stays active and `/health` shows the error.

**Default file.** `serve` creates the config file when it does not exist or holds only white space, with the content of `examples/mcp.json` (embedded with `go:embed`, so the image carries exactly the file of the repository; a test compares both). It never changes a file with content, writes atomically (temporary file in the same directory, synced, hard-linked or renamed into place, mode 0600), does not create the parent directory and logs what it did. A failure is only a warning; loading the file then reports the problem. `validate`, `doctor` and the other commands never write the file.

### 3.2 `${VAR}` substitution

In **all** string values of `command`, `args`, `env`, `url`, `headers`. Syntax `${VAR}` and `${VAR:-default}`, escape `$${`. Source is only the process environment of MCPortal, applied once (no recursion). Missing variable without default → `config_error` for the server, naming the variable (never its value); no silent empty replacement. Resolved values never appear in logs, errors or `/health`.

### 3.3 Settings (env, with `_FILE` variant for secrets)

`MCPORTAL_CONFIG`, `MCPORTAL_DATA` (SQLite, caches), `MCPORTAL_LISTEN` (default `:8080`), `MCPORTAL_PUBLIC_URL` (for links handed to bots), `MCPORTAL_IDLE_MINUTES`, `MCPORTAL_MAX_BODY_MB` (default 64, because binary files pass through as Base64), `MCPORTAL_TRUSTED_PROXIES` (CIDR; only from there `X-Forwarded-For` is trusted), `MCPORTAL_BOT_RATE`/`MCPORTAL_BOT_BURST`/`MCPORTAL_BOT_CONCURRENCY` (per-bot limits, defaults 50/s, 200, 64), `MCPORTAL_SECRET_KEY` (32 bytes, secretbox), `MCPORTAL_CHILD_UID/GID` (see 4.5), `MCPORTAL_APPROK_URL`, `MCPORTAL_APPROK_TOKEN`, `MCPORTAL_APPROK_CALLBACK_SECRET`, `MCPORTAL_APPROK_ACTION` (default `mcportal-unlock`), `MCPORTAL_DOCKER_URL` (socket proxy for container wake, 12.1) and `MCPORTAL_DOCKER_SANDBOX_URL` (separate socket proxy for the sandbox, 12.2), `MCPORTAL_LOG_LEVEL`. `MCPORTAL_OPERATOR_PASSWORD_FILE` (path of a file with the operator password, see 12.6). `MCPORTAL_PACKAGES` (directory of the installed packages, default `/packages`) and `MCPORTAL_PACKAGES_LOCK` (the lock file, default `lock.json` in that directory), both absolute paths (12.7). Password hash, TOTP and bot tokens are **not** in env but in SQLite; they are set via CLI, or created at start from files (12.6).

### 3.4 Hot reload

Poll every 2 s on size/mtime/hash (no fsnotify; unreliable with Docker bind mounts of single files). The whole file is parsed and validated, then **compared per server**:
- unchanged → untouched;
- changed start parameters (`command`, `package`, `bin`, `python`, `args`, `env`, `url`, `headers`, `image`) → the server is restarted (stdio: sleeps, next call starts with the new config; HTTP: reconnects);
- `allowTools`, `denyTools`, `unlock`, `rateLimit`, `pinTools`, `secretScan`, `idleMinutes`, `description` take effect **immediately without restart** (including adding/removing `unlock`, `rateLimit` or `secretScan`);
- removed → stop; new → create.

Every change is logged with server name and field names (without values).

---

## 4. Server lifecycle

### 4.1 States
`starting`, `up`, `down`, `sleeping`, `stopped` (internal/removed only) and `config_error`. These status words are part of the public behaviour, because bots and skills check them.

### 4.2 Behaviour
- **stdio (on-demand):** no start at boot. The first call/wake starts the child (budget 120 s, covers `npx -y` cold starts and, for a server with `package`, waiting for its install, 12.7), then an idle timer (`idleMinutes`, otherwise default 60). The timer is reset only by real calls, not by pings. When sleeping: wait up to 30 s for running calls, then abort; child gets SIGTERM to its process group, after 5 s SIGKILL.
- **HTTP (always connected):** connected at boot, ping every 60 s (two failures → `down`). Any JSON-RPC error answer to the ping proves that the server is alive, because a server need not implement ping (it answers `-32601`); only `-32000` and `-32001` (connection or session lost) count as a failure, as do a timeout and a transport error. Protocol version 2026-07-28 has no ping, so the check is `server/discover` from that version on, and only then. The log line `ping failed` carries the reason.
- **Crash of a stdio child:** state `down`, **no** background restart; the next call starts it (on-demand principle).
- **Tool snapshot:** after every successful `tools/list`, stored in SQLite (key: server name + hash of the start parameters). `list_tools`/`toolCount` answer from the snapshot for sleeping servers and pre-warm them in the background (prewarm, `singleflight`). Without a snapshot `list_tools` wakes the server and blocks.
- **Timeouts:** `call_tool` 5 min, reset by progress notifications of the upstream.

### 4.3 Design choices
1. **Reconnect on the next call.** If an HTTP server is `down` at call time, MCPortal tries to reconnect **immediately** (10 s) and then runs the call. The background backoff is short and capped: 1 s, doubling, **cap 30 s**, jitter, reset after 60 s stable; continuous, never gives up.
2. **No blind retries:** if a call fails **after** it was sent, it is retried only if the tool declares `readOnlyHint: true` and the call did not use up a single-call grant (the operator approved that one call, so it is never sent twice; a call inside a time window is retried like any other); otherwise an error with a hint is returned, the server goes `down` and reconnects in the background.
3. **Clear errors** with a code and a cause (see 5.2).
4. **Clean process hygiene:** children in their own process group, stderr in a bounded ring buffer plus debug log with server name, zombies handled by a `cmd.Wait` goroutine and `tini` in the image.
5. **Clean shutdown:** SIGTERM → stop accepting, after 5 s abort running calls, stop children by process group (at most 2 s), close DB, **exit code 0 within 8 s** (CI test). Docker's default stop timeout is 10 s; exceeding it ends in SIGKILL and exit code 137.
6. **Process environment:** children do **not** receive the environment of MCPortal (via `${VAR}` it holds the secrets of all servers), only `PATH`, `HOME`, `LANG`, `TZ`, cache variables and the `env` of the respective server.

### 4.4 Container wake and sandbox
See 12 (v1 extensions).

### 4.5 Trust boundary of the children
stdio children are third-party code with access to shell, mail or DNS. If a child runs under the same UID as MCPortal, it can read and write the SQLite file (grants!) and keys, i.e. **set grants itself**. To keep it away from `/proc/<ppid>/environ` (where the secrets of `${VAR}` substitution live), MCPortal makes itself non-dumpable (`PR_SET_DUMPABLE 0`) before it starts the first child, so that `/proc/<pid>/environ` and `/proc/<pid>/mem` are no longer readable for the same UID; if that fails, the child is not started. This does not replace the UID separation, because the files stay readable. Therefore MCPortal starts children via `SysProcAttr.Credential` under a **different, unprivileged UID/GID** (`MCPORTAL_CHILD_UID/GID`); the data directory is `0700` and owned by MCPortal. If the setting is missing, `mcportal doctor` and the start log warn loudly, whether MCPortal runs as root or not. Landlock remains optional hardening (some kernels do not provide it; `doctor` shows what is enforced).

---

## 5. `/hub` and meta-tools

Streamable HTTP via the go-sdk, **stateless** (every request authenticated on its own, no session state), both protocol revisions of the SDK. Answers come both as `structuredContent` and as JSON text.

### 5.1 Tools
| Tool | Arguments | Answer / behaviour |
|---|---|---|
| `list_servers` | – | `servers[]`: `name`, `description` (config text, otherwise server name), `status`, `toolCount`, `memoryBytes` (resident memory of the process tree of a running stdio server, in bytes; absent otherwise, see 12.8), `cpuPercent` (its CPU use since the previous status request, in percent of one core; absent otherwise, 12.8); for locks additionally `locked`, `lockedTools`, `lockedUnlessReadOnly` (present and `true` if the server has `lockUnlessReadOnly`, 7.4), `argumentLockedTools` (the tool patterns of the unlock rules, of which a call is locked if its arguments match, 12.12), `unlockedTools` (for the calling bot: the tools it holds a time window for, each as `{tool, unlockedUntil}`); for a server with `pinTools` additionally `pinned` (`true`) and `pendingTools` (how many tools wait for the operator's approval, 12.10; absent while 0 or while the tools are not known). Never wakes anything. |
| `list_tools` | `server` | Names, one-liners (first line, ≤120 characters), annotations unchanged from the upstream, `hasOutputSchema`, `locked` (true if a call needs an unlock, including by `lockUnlessReadOnly`, 7.4), `lockedWhen` (for a tool that an unlock rule locks only for some arguments: the conditions in words, 12.12; `get_tool_schema` has it too), `changePending` (`true` for a tool that the server changed after its approval: what is shown is the approved definition, 12.10). Filters applied; on a server with `pinTools` only approved tools are listed. |
| `get_tool_schema` | `server`, `tool` | Full description, `inputSchema`, `outputSchema`, annotations, `locked`, `changePending` (12.10). |
| `call_tool` | `server`, `tool`, `arguments?` | Gate → filter → wake if needed → call. Upstream result unchanged (content, `structuredContent`, `_meta`, `isError`); on a server with `secretScan` set to `block` for the direction, a call with a secret in its arguments is refused and a result with a secret is replaced by an error (12.11). |
| `wake_server` | `server` | Starts an on-demand server (blocks until `up`, 120 s). For always-connected HTTP servers: error "always running"; for servers with `wake` it starts the container. The answer has `server`, `status` and, for a running stdio server, `memoryBytes` and `cpuPercent` (12.8). `cpuPercent` needs an earlier status reading of the running process, so it is absent right after a start (the usual case for a wake) and present when the server was already running. |
| `sleep_server` | `server` | Stops immediately; restarted on the next call. The answer has `server` and `status`. |
| `request_unlock` | `server`, `tool`, `minutes?`, `reason?` | see 7. `tool` is required: a time window covers that one tool. `reason` is a short line of text on what the unlock is for (7.1). Visible only if at least one server has `unlock`. |
| `lock_server` | `server` | Ends the bot's own grants for the server; can never unlock anything. |

### 5.2 Errors
Tool errors (`isError: true`) with text `<code>: <message>` and a structured `code`: `unknown_server`, `unknown_tool`, `server_down`, `wake_timeout`, `locked`, `deny_cooldown`, `denied`, `invalid_arguments`, `upstream_error`, `timeout`, `config_error`, `rate_limited`, `tools_changed`, `secret_detected`. Messages name the state and the next step; never hosts, headers, env values or paths. `unknown_tool` adds up to three similar names ("did you mean"), taken only from the tools the bot may see; the tool name (and the server name of `unknown_server`) is shown cut at 128 bytes. `invalid_arguments` also covers arguments that do not fit the tool's `inputSchema` (checked after the filter and before the unlock gate, so a call that cannot work uses up no approval; an unusable schema lets the call through). The check needs the tool's schema, so it only runs once the server's tools are known (the server has been up since MCPortal started, or its tools were read): for a server whose tools are not known yet there is no schema check, and the call goes on unchecked, as before, without waking the server just for the check. The same holds for a schema that names a JSON Schema version other than draft-07 or 2020-12 in `$schema` (draft-04, 2019-09, ...) and for a schema that cannot be translated: the call is not checked (a warning in the log names the tool), it is never refused for the schema's sake. The message names the rule and where it was broken, never a value of the arguments; it is cut at 400 characters.

### 5.3 Gate order
Auth → bot's server list → filter (unknown?) → schema check → secret scan of the arguments (12.11) → call limit (12.9) → unlock gate (the tool's lock, and the unlock rules on its arguments, 12.12) → wake → call → secret scan of the result (12.11). The filter acts before the wake, the gate before every forward. The call limit comes after the filter and the schema check, so it says nothing about a tool the bot may not see and a call that cannot work uses none; it comes before the gate, so a call over the limit neither asks for an approval nor uses one up. The secret scan of the arguments (12.11) comes after the filter and the schema check, so it says nothing about a tool the bot may not see and nothing about a call that cannot work; it comes before the call limit and the unlock gate, so a call that is refused for a secret uses no call of the limit, uses no approval and never becomes an unlock request (whose arguments the operator would read and the database would keep). Tool pinning (12.10) acts on the tool list itself, before all of these: a tool that the operator has not approved is not in the list, so the filter step answers `unknown_tool` for it, and the schema check, the lock decision and the retry rule read the approved definition of a tool that the server changed.

---

## 6. Authentication

- **Bots:** `Authorization: Bearer mcp_<43 characters>` (32 bytes `crypto/rand`, base64url). **One token per bot**: `mcportal token create <bot>` shows it **once**, only SHA-256 is stored (table `clients`: name, hash, prefix, created, last used, `disabled`). `token list|revoke|rotate`. The bot name in the token record is the identity for gate, grants and audit. Lookup by the stored prefix (first 12 characters), then constant-time comparison of the SHA-256; `last used` is written at most once per minute; `revoke` disables the bot (its audit entries stay), `create` on a revoked bot issues a new token.
- **Protection:** failed attempts max. 10 per 15 min per IP → 429, log line `authentication failure from <ip>` (for fail2ban); IP from `X-Forwarded-For` only for `MCPORTAL_TRUSTED_PROXIES`. Per-client rate and concurrency limits (configurable, generous defaults), body limit `MCPORTAL_MAX_BODY_MB`, `ReadHeaderTimeout` 10 s, no overall write timeout on `/hub`.
- **Operator** (web/CLI only, not `/hub`): password with Argon2id, optional TOTP (RFC 6238, ±1 step, reuse of a step forbidden), details in 9.
- **Without** a password set, `/login` and `/unlock` are disabled (the start log says so); `/hub` still works.
- No OAuth, no DCR.

---

## 7. Unlock core

### 7.1 Flow
1. A bot calls a locked tool or `request_unlock{server, tool, minutes?}`. MCPortal first checks for an existing valid grant.
2. Otherwise it creates a **request**: ID (128 bit, `crypto/rand`), **code** (6 characters, unambiguous alphabet, `crypto/rand`), bot, server, tool, argument hash, duration, time, validity **10 min**, state `pending`. Only **one** open request per bot+server (dedup; avoids spam in approk).
3. Answer to the bot: `status: pending`, `code`, `expiresAt`, a link to the password page and, if configured, the approk approval link. The bot tells the operator the code in the chat; the operator compares it with the code in approk or on the page.
4. Decision via **approk** (duration = requested by the bot, yes/no) **or** via the **password page** (the operator picks the duration up to `maxMinutes`) or via the **CLI**. The first decision wins; state changes `pending → granted|denied|expired` are atomic (`UPDATE … WHERE state='pending'`, exactly one row).
5. The bot repeats the call; the gate lets it through.

**Reason.** `request_unlock` takes an optional `reason`: one line of text, at most 200 characters, without control characters (a longer one, one with a line break or one that is not a string is refused with `invalid_arguments`, and the answer does not repeat it; blank means none). It is kept with the request and shown to the operator on the password page (row "Reason", marked "written by the bot") and in the approk run's reason (`; reason, written by the bot: "…"`). It comes from a model and is not trusted: it is HTML-escaped on the page, invisible and direction-changing characters are written out (`\uXXXX`, `\UXXXXXXXX` beyond U+FFFF) on the page and in approk ("invisible" means what Go's `unicode.IsPrint` does not print or the format characters of category Cf; look-alike blanks that print, such as U+2800 or U+3164, stay), and in approk, where the text sits between double quotes, backslash and double quote are masked (`\\`, `\"`) so that it cannot end the quotation, and it is never part of a decision: a grant depends only on bot, server, tool and duration. A request that is already open keeps the reason it was made with (one open request per bot and server). The audit log, logs, events and `mcportal unlock list` do not carry it.

### 7.2 Grants and binding
- **Time-window grant** (duration 1…`maxMinutes`): bound to **bot + server + tool**; covers exactly that tool and no other locked tool of the server; fixed expiry, use does not extend it. A bot that needs several tools asks for each of them (one open request per bot and server at a time, 7.1). `request_unlock` **requires** `tool`: without one there would be nothing to bind the window to, and a window for "whatever the bot calls next" is the server-wide unlock that this binding replaces. `tool` must be the name of one tool that the server locks, not a pattern (`*` is refused), so that an approval never covers more than the operator saw. The same holds for the operator's unlock in advance (password page, `mcportal unlock grant --bot B --server S --tool T --minutes N`). Password page, `mcportal unlock list`, the approk run (parameter `tool`), the audit entry (column tool), the log line and the events name the tool. When the operator answers a single-call request with a time window (9.2), the window is bound to the tool of that request.
- **Windows from earlier versions:** a time window written before this binding has no tool and covered every locked tool of its server. It is never read as a window for any tool: the database migration that introduces the binding ends such windows (the bot asks again) and writes one audit entry `grant_ended` per window that was still running; open requests for minutes without a tool end as `expired` (their approk run is cancelled like that of any request MCPortal ends). Single-call grants and requests that name a tool are unchanged.
- **Single-call grant** (`minutes = 0`, "only this call"): bound to **bot + server + tool + argument hash** (SHA-256 over canonical JSON, numbers as `json.Number`); **consumed atomically** at the gate. A locked `call_tool` without a grant automatically creates a single-call request with exactly this tool and hash.
- **Canonical arguments:** the arguments of every `call_tool` are parsed once, strictly. A repeated object key (at any depth), keys of one object that differ only in case (`path` and `Path`, which Go's `encoding/json` matches to the same struct field), invalid UTF-8 and an unpaired `\uD800` surrogate escape are refused with `invalid_arguments`, because parsers resolve them differently (first key wins, last key wins, U+FFFD). What passes is re-encoded canonically (sorted keys, numbers as written, no insignificant whitespace), and exactly these bytes are shown to the operator, hashed and forwarded to the server, so that an approval always covers what runs.
- The duration is never larger than the server's `maxMinutes`, even if a bot or approk names more (capped, logged). The limit also applies to windows that already exist: after a reload with a lower `maxMinutes` a window ends at most that long after it began; with `maxMinutes: 0` or without `unlock` settings it ends at once. The gate computes this per call, the sweeper writes it to the stored grants (audit `grant_shortened` and `grant_revoked`).
- Denial → `deny_cooldown` of 2 min for the same bot+server combination. The first call of the same bot to the same tool after the cooldown, within an hour of the denial, gets `denied` once (with the time of the denial), unless the bot already got `deny_cooldown` for that tool; only the next call creates a new request. Which bots were told is kept in memory (at most 10,000 entries, each for an hour), so after a restart a recent denial can be reported once more; grants and requests are not affected by it.
- All data in SQLite; grants survive restarts; **no in-memory cache**, the gate reads per call (local, indexed), so CLI changes take effect immediately.
- **Sweeper** every 5 s: remove expired grants/requests; when the last grant of an on-demand server ends, put it to sleep.
- **Gate** acts before every forward to a locked server (with `tools: ["*"]` for all tools; `list_tools`/`get_tool_schema` stay allowed so the bot knows what exists).

### 7.3 Audit
Table `audit`: time, actor, event (`request_created`, `granted_via_approk|password|cli`, `denied`, `expired`, `grant_used`, `grant_revoked`, `login_ok|fail`, `token_*`, `secret_warned`, `secret_blocked` (12.11)), bot, server, tool, request ID. **No arguments**, only the hash. Visible in `/unlock` and via `mcportal audit`.

### 7.4 Lock by annotation (`lockUnlessReadOnly`)
`unlock: {"lockUnlessReadOnly": true}` also locks every tool of the server that the server does **not** report with `readOnlyHint: true`, so a new or unknown writing tool is closed without anyone editing the config. It is **off by default**: a server without the option locks exactly what `tools` names, as before.

- **Rule:** a tool is locked if a pattern of `tools` matches it **or** (option on) the server does not report it read-only. A tool without annotations, with `readOnlyHint: false`, with `readOnlyHint: true` together with `destructiveHint: true` (the hints contradict each other, so the claim is not believed) and a tool that is not in the tool list all count as not read-only. If a server lists a name more than once, the tool is read-only only if every entry says so. Without `tools` the option is the whole rule (`tools` then defaults to none instead of `["*"]`); with `tools` both apply. `"tools": []` stays an error.
- **Annotations are not trusted, they only lock more.** The hint comes from the server. It never opens a tool that a pattern of `tools` names, and a tool that is not listed or whose annotations are not known is locked. It can still keep a tool *open* that no pattern names: a server that claims `readOnlyHint: true` for a writing tool is believed. For servers that are not trusted to describe themselves, name the tools in `tools` (`["*"]` locks all).
- **Fail closed:** a server whose tools are not known yet (never started, no snapshot) has no annotations to read, so every tool is locked until `list_tools` (or a first start) has fetched them; the gate acts before anything is woken. The hint is read from the last tool list (live or snapshot); a server that changes an annotation between two sessions is read as of its last list.
- **Where it acts:** the same decision is used by the gate of `call_tool`, `list_tools` and `get_tool_schema` (`locked`), `request_unlock` (a tool that is not locked is refused: "call it directly") and the operator's unlock in advance. Order of checks is unchanged: bot's server list → tool filter → schema check → unlock gate. A tool that a filter hides stays `unknown_tool`. The CLI (`mcportal unlock`) does not know the tool list and therefore accepts any tool name of such a server.
- **Config:** `lockUnlessReadOnly` must be `true` or `false` (`null` = off); any other value, an unknown field or `tools: []` puts the server out of service (`config_error`), like every mistake in `unlock`. A change is applied by the hot reload.

---

## 8. approk binding

MCPortal is an **ordinary API client** of approk; approk stays unchanged. Everything sits behind an `Approver` interface (`Request(ctx, Request) (RunRef, error)`, `Reconcile(ctx, RunRef) (Outcome, error)`), so approk is replaceable and tests use a fake.

### 8.1 Setup (config only on the approk side)
- API client `mcportal` permitted **only** for the action `mcportal-unlock`, for reading its own runs and (right `cancel`) for cancelling them. When MCPortal ends a request itself (expiry, a decision on the password page or CLI, bot token revoked), it cancels the approk run, so that a late approval cannot show `succeeded` without an unlock. This is best effort: a durable flag per request (`approk_cancel_done`, set when approk answered or MCPortal gave up after an hour) makes the sweeper retry; a missing right is logged once and not retried; `404`/`409` mean there is nothing left to cancel. Runs that approk decided are never cancelled.
- Callback URL on the client: `https://<mcportal-host>/approk/callback` (or http on the LAN); approk generates the signing secret once → `MCPORTAL_APPROK_CALLBACK_SECRET`.
- Fixed action:
```yaml
id: mcportal-unlock
title: "MCPortal: unlock server"
approval: required
rate_limit: {max: 20, per: 1h}
params:
  - {name: server,  type: string, pattern: '^[a-z0-9][a-z0-9_-]{0,63}$', required: true}
  - {name: minutes, type: int, min: 0, max: 240, required: true}      # 0 = only this call
  - {name: tool,    type: string, pattern: '^[A-Za-z0-9_.*-]{0,128}$', default: ""}
  - {name: code,    type: string, pattern: '^[A-HJ-NP-Z2-9]{6}$', required: true}
  - {name: bot,     type: string, pattern: '^[a-z0-9][a-z0-9_-]{0,63}$', required: true}
parts:
  - {id: confirm, title: "Confirm unlock", purpose: "Harmless read-only access to MCPortal; MCPortal grants access itself after checking the run",
     category: safe, executor: mcportal, language: http, code: "call health"}
```
`server` is a pattern, not an enum: new locked servers need no approk change. approk sees **server, tool, duration, code and bot name** and, for a single call, the **canonical arguments of the call** in the optional parameter `arguments` (display only; the grant stays bound to their hash). Arguments that do not fit the parameter (8192 characters) are not sent; the run says that they are too large to show.

### 8.2 Flow
- `POST /api/v1/actions/mcportal-unlock/runs` with `params` and a short `reason` (the text "MCPortal unlock request" plus a short request ID and, for a single call, `one call of <tool> on <server>`) → `run_id`, `approval_url`. `run_id` is stored on the request (`approk_run_id`, unique).
- The bot receives the code and `approval_url`.
- approk sends `approved`, `denied`, `expired`, `run_finished` (headers `X-Approk-Signature: t=…,v1=HMAC-SHA256(secret, t+"."+body)`, `X-Approk-Delivery`, `X-Approk-Event`). The body never contains parameters.

### 8.3 Replay protection and binding
The callback endpoint **grants nothing itself**. It is only a wake-up call for `Reconcile(run_id)`. The decision comes from MCPortal's own record plus a **query back to approk**:
1. **Signature:** timestamp `t` at most 5 min old and at most 1 min in the future; HMAC-SHA256 in constant time (`hmac.Equal`); body ≤ 64 KiB (limited before reading); method POST. Failure → 401, without a reason in the body.
2. **Replay:** `X-Approk-Delivery` is stored in `approk_deliveries` (kept 24 h, indexed); known ID → 200 without effect.
3. **Mapping:** `run_id` must belong to one of MCPortal's own requests in state `pending`; unknown → 200, ignored (no retry storms; approk retries only on 5xx/408/429).
4. **Query back:** `GET /api/v1/runs/{id}` with MCPortal's own token. Grant **only** if action = `mcportal-unlock`, state = `succeeded`, the run's parameters match the request (server, minutes, tool, code, bot) and the run started after the request. `denied`/`expired`/`stale`/`cancelled` end the request (denial with cooldown).
5. **Exactly once:** state change `pending → granted` is atomic; a second callback or poll for the same `run_id` changes nothing. Duration and binding come **from MCPortal's own request**, never from the callback.
6. **Details:** the delivery ID is taken from the signed body (`delivery_id`), the header must agree; a failed query back answers `503` and records no delivery, so approk retries; a run counts as "started after the request" if its `created_at` is at most 1 minute (clock tolerance) before the request; only `denied` starts the cooldown, other final states end the request without one; a single-call grant is valid 10 minutes; `request_unlock` without `minutes` asks for 60 minutes (capped to `maxMinutes`); `request_unlock` with `minutes: 0` is refused, single-call requests come from the locked call itself.
7. **Poll as fallback:** while requests are open, MCPortal polls the runs every 5 s. If the callback fails (or no URL/secret is configured) it still works; without a secret MCPortal has **no** inbound endpoint for approk.

### 8.4 Threat model
| Risk | Effect in MCPortal | Countermeasure |
|---|---|---|
| Additional approval authority: whoever may approve in approk (or controls approk) can unlock | Intended for convenience, but a second path exists next to the password page. | Only unlocks that a bot requested at MCPortal before (binding to MCPortal's own request); duration capped by `maxMinutes`; approk approval requires approk's TOTP; a forged callback alone is never enough (query back); empty `MCPORTAL_APPROK_*` = approk path off; CLI/password path remains; audit shows the path per grant. Residual risk documented in `SECURITY.md`. |
| Tool arguments leave MCPortal | – | approk receives the canonical arguments of a single call so that the approver sees what runs: exactly the bytes the password page shows, escaped alike, never more, and never when they are too large to show. approk keeps them with the run, so a secret in an argument is also visible there (docs/approk.md). MCPortal itself stores them only as a hash after the decision. |
| The inbound grant endpoint needs replay protection, key handling and binding to exactly one call | The endpoint is only a wake-up call. | 8.3: signature, time window, delivery ID, run ID once, query back, binding (single-call grant to tool+hash). Secret only via env/file, never logged; rotation = set a new secret in approk. |
| Proprietary protocol on the access path | – | No proprietary protocol: approk's public REST API and documented callbacks. `Approver` is replaceable. |
| approk unavailable | The request fails **closed** with a clear message | Fallback password page/CLI. |
| A stdio child reads MCPortal's state | It could create grants | Separate child UID (4.5). |

---

## 9. Password page and CLI

### 9.1 Pages (`html/template`, no third-party JS, no CDN)
- `/login`: password, plus code if TOTP is enabled. Throttling per IP and globally (growing pause after failures).
- `/unlock` (overview, login required): open requests with bot, server, tool, **full arguments** (≤ 8 KiB, marked as "written by the model", masked/escaped), code, time left; active grants with **"Lock now"**; "unlock in advance" form for bot+server+tool; latest audit entries.
- `/unlock/live` (login required, **not** counted as session activity, 401 without a session): the three changing parts of the overview (open requests, active grants, latest audit entries) as an HTML fragment. `/static/live.js` fetches it every 5 s, pauses while the tab is hidden, never replaces a part that has the focus, announces new requests to screen readers and stops with a notice when the session has ended. This needs `connect-src 'self'` in the CSP and nothing else; without JavaScript the overview works as before.
- `/servers` (login required): one row per configured server with name, kind (`stdio`, `http`, `docker`), status (shown as "running" for `up`, "config error" for `config_error`, otherwise the status word), uptime since the current session came up, memory and CPU use (12.8), number of known tools and the last error (the config error, or why the last start failed or the connection was lost; escaped). "-" where a value does not apply or is unknown. Without servers it says so. The header of the signed-in pages links to `/servers` and `/unlock`.
- `/servers/live` (login required, **not** counted as session activity, 401 without a session): the table of `/servers` as an HTML fragment, refreshed by the same `/static/live.js` as the overview.
- `/unlock/r/{id}`: target of the link the bot receives; the link alone unlocks nothing, it leads to the login and then to the request. Valid 10 min.
- Decision: choose a duration (up to `maxMinutes`; default = requested), **Deny** (2 min cooldown). "Only this call" only if the arguments can be shown in full.
- Grants require a **fresh login** (≤ 15 min); otherwise password/TOTP again.

### 9.2 Sessions and security
Session token 256 bit, stored only as hash; cookie `HttpOnly; Secure; SameSite=Strict`; idle 30 min, absolute 8 h; CSRF token per session; strict CSP, `X-Frame-Options: DENY`; Argon2id (2 passes, 64 MiB, 2 threads); TOTP secret encrypted with secretbox (`MCPORTAL_SECRET_KEY`); changing password/TOTP ends all sessions.

**Details:**
- **Arguments:** a single-call request keeps its canonical JSON arguments in `unlock_requests.arguments` only while it is pending, up to 8 KiB; a trigger clears them when the request is decided or expires. Larger arguments are not stored, and then "only this call" is not offered. The page escapes them, shows invisible and direction-changing characters as `\uXXXX`, and marks them as written by the model.
- **Durations:** the operator may answer a single-call request with a time window instead of the single call; the window is for the tool of that request, and the choice is capped by `maxMinutes`.
- **Login:**
  - Login CSRF uses a `SameSite=Strict` cookie that the form repeats.
  - Each login creates a new session, against session fixation.
  - After 3 failures from an address (IPv6 per /64), each attempt waits; the pause doubles per failure, up to 15 min.
  - After 30 failures from all addresses, the same pause applies globally.
  - Failures are forgotten after an hour. The log line is `login failure from <ip>`.
- **TOTP:** `mcportal totp enable` prints the secret and the otpauth URI and asks for a code before it switches TOTP on; the confirmation step cannot be reused for a login.
- **Cookies:** cookies drop `Secure` only if `MCPORTAL_PUBLIC_URL` starts with `http://`.
- **Bot link:** bots receive `unlockUrl` only if `MCPORTAL_PUBLIC_URL` is set and a password exists.

### 9.3 Storage
SQLite (WAL, `busy_timeout`, foreign keys), embedded migrations. Tables: `clients`, `operator`, `sessions`, `unlock_requests`, `grants`, `approk_deliveries`, `tool_snapshots`, `tool_pins`, `audit`.

### 9.4 CLI (`mcportal …`)
`serve`, `packages install|list|prune`, `update [--install]` (fixed packages, 12.7), `validate [--config]` (checks the config, lists warnings, among them **unpinned** `npx`/`uvx` packages with `@latest` or no version, and the secret files of the startup provisioning), `doctor` (UID separation, permissions, Docker access, kernel hardening, secret files), `token create|list|revoke|rotate`, `passwd`, `totp enable|disable`, `unlock list|grant|revoke` (emergency path without password page and approk), `pin list|show|approve|revoke` (approve the tools of servers with `pinTools`, 12.10), `audit`, `version`. The CLI runs in the container (`docker exec`) and works directly on the SQLite file.

### 9.5 Endpoints
`/hub` (Bearer), `/approk/callback` (HMAC), `/livez`, `/healthz`, `/readyz` and `/version` (open probes, 12.4), `/health` (open: only `{"status":"ok"}`; with Bearer: the servers of the bot's access list, status, config errors, `memoryBytes` of running stdio servers (12.8), version), `/metrics` (off by default, 12.4), `/login`, `/logout`, `/unlock…`.

---

## 10. Operations and migration

### 10.1 Image (container host; operations and deployment are handled by ops)
Multi-stage: Go builder (Go 1.27.x) → slim Debian base image (current stable variant). **Includes the runtimes needed by the stdio servers**:
- `tini` (PID 1), `ca-certificates`, `tzdata`, **`git`** (some uvx servers install via `git+https`).
- **Node + npm** in the current stable version.
- **uv** in the current version and **CPython 3.12 and 3.13 pinned in the image** (`UV_PYTHON_INSTALL_DIR`), because some servers require `--python 3.13`. `UV_PYTHON=3.12` as default for servers without `--python`.
- Caches (`NPM_CONFIG_CACHE`, `UV_CACHE_DIR`, `HOME` of the children) on a persistent volume, so on-demand starts are fast and restarts reload nothing.
- **Server-specific files and data directories** (e.g. local server scripts, prebuilt binaries, local Python wheels, data of file-system servers) come via volume or image layer and must sit at the **same absolute paths** that the config expects, otherwise the config cannot be reused unchanged.
- Runs as root with privilege separation towards the children (4.5), optionally `cap_drop: ALL` except `SETUID`, `SETGID`, `KILL`; healthcheck `mcportal healthcheck`; multi-arch image `ghcr.io/wackearl/mcportal`, signed releases.
- Unpinned packages (`npx`, `uvx`) remain possible and `validate` warns about them. The alternative is `package` (12.7): installed once into `/packages` (a volume, root-owned, not writable for the servers) at an exact version from a lock file, started without `npx`, `uvx` or a shell.

### 10.2 Migration
1. New hostname (e.g. `mcportal.example.com`; DNS/proxy by ops), **parallel operation** with the existing hub; the same `mcp.json` mounted read-only in both (note: stdio children then run separately per hub; watch exclusive resources).
2. One token per bot (`token create`), the bot's connector is switched to the new URL with a fixed header. Bots move one by one, starting with a pilot bot.
3. Parity check per bot (script checklist: `list_servers`, one read call per server type, one unlock run via approk and via the password page).
4. The old hub stays unchanged for at least 7 days after the last bot has moved (way back = switch the connector back); then shut down.
5. Update skills and wiki texts (`request_unlock` gains `minutes`). Open grants are **not** migrated.

### 10.3 Operating rules
Logging `log/slog` JSON (server and bot as fields, no secrets/arguments), version at start, one start line per locked server. Releases: semantic versioning, CHANGELOG, release candidates, final version only with the operator's approval.

---

## 11. Tests

Everything with `go test -race -count=1 ./...` (required in CI, golangci-lint 2.16.0, `govulncheck`, CodeQL). Every fix gets a regression test (red first, then green).
- **Unit:** config (Claude-style format, `${VAR}`, escape, missing variable, strict `unlock` fields, reload diff), tool filter, argument hash (canonical, numbers), unlock state machine (atomic transitions, deny cooldown, dedup, capping), token/password/TOTP/session logic, callback check (time window, replay, wrong signature, unknown run ID, mismatched parameters).
- **Integration with real transports:** fake MCP servers (stdio via re-exec of the test binary, HTTP via `httptest`), in-process approk fake (signed callbacks, `GET /runs/{id}`), tests for wake/idle/crash/reconnect/backoff with a controllable clock, gate before wake, single-call grant consumption, parallel wakes (`singleflight`), shutdown exit code 0 in < 8 s, also with a running call.
- **Security:** a child cannot read MCPortal's env and SQLite (UID separation, container test only), body/header limits, CSRF, session fixation, no secrets in logs (log scan in the test), fuzzing for the config parser, the callback body, the signature header, the canonical tool arguments and the client address.
- **Compatibility:** synthetic fixture with the field combinations of a real `mcp.json`; comparison of the previous setup and MCPortal per meta-tool; contract test against an approk release (load action, create run, callback signature, `GET /runs`); implemented with the pinned, checksum-verified release binary instead of the image, which needs no container runtime in CI (details in [approk.md](approk.md)).
- **Container tests** (image build in CI): `node`, `npx`, `uvx`, `git`, Python 3.12/3.13 present; one `uvx --python 3.13` start.
- **Real test before release:** parallel operation on a test host (ops); no emulator/browser needed.

---

## 12. v1 extensions

Required in v1: stdio+HTTP, `env`, `headers` with fixed `Authorization`, `${VAR}`, `allowTools`/`denyTools`, `unlock` with `tools`/`maxMinutes`, on-demand with `idleMinutes`, `wake_server`/`sleep_server`, `description` in `list_servers`, hot reload – all covered in sections 3–5. The features below are also part of v1:

### 12.1 Container wake
For **HTTP** servers whose container is normally stopped (example: a browser automation server). Config: `"wake": {"containers": ["<name>", …], "readyTimeoutSeconds": 120, "idleMinutes": N}`. The first call (or `wake_server`) starts the containers **in the given order**, waits for a successful upstream connection; after idle the connection is closed and the containers are stopped. Access **only via a Docker socket proxy with an allowlist** (`MCPORTAL_DOCKER_URL`); MCPortal never holds the socket; it only uses start, stop and inspect for the names listed in the config. **MCPortal stops only containers it started itself** (if a container is already running, e.g. started manually, it is adopted and not stopped). It does not replace the container itself and does not apply to permanently running wrappers. **Not in v1:** multi-container chains (e.g. emulator + device bridge: ordering, about 80 s until ready, occupancy lock, saving logs before stop) – pre-stop hooks are missing for that.

**Details:** a server with `wake` behaves like a stdio server (no connect at start, no background reconnect after a loss or a failed wake; the next call wakes it). `wake.idleMinutes` wins over the server's `idleMinutes`. The connect is retried every second until `readyTimeoutSeconds`; each attempt gets at most the HTTP connect budget. Containers are stopped in reverse order with a Docker stop timeout of 10 s (on MCPortal's shutdown half of the shutdown budget), after the session was closed; a new wake waits for a running stop so that it never adopts a stopping container. A changed `wake.containers` restarts the server, `readyTimeoutSeconds` and `idleMinutes` apply in place. The start hash covers the container list only when `wake` is set, so tool snapshots of other servers stay valid. Docker socket proxies cannot restrict container names; the deployment guide asks for an internal network instead.

### 12.2 Docker sandbox for stdio (in v1)
A third-party stdio server can run in a locked-down container instead of a process on the MCPortal host.

**Config:** `"type": "docker"` with `image` (required, **digest only**: `repository[:port]/path@sha256:<64 hex>`; a tag can move, so a tag is `config_error`), `args` (the container command; the image's entrypoint is kept), `env` (the only environment of the container; MCPortal's own environment never goes in), `network` (`none`, the default, or `bridge`; no other values, so a server can never join the networks of other containers) `memory` (`16m`–`16g`, default `512m`), `user` (numeric `uid` or `uid:gid`, never 0; default `65534:65534`, because an image's own user is often root) and `cpus` (a number, `0.1`–`64`, default `1`). `command`, `url`, `headers` and `wake` are not allowed with `type: "docker"`; `image`, `network`, `memory`, `user` and `cpus` are not allowed for other types. Everything else about the container is fixed by MCPortal.

**Container:** one container per start, named `mcportal-sandbox-<name>` and labelled `io.github.wackearl.mcportal.sandbox=<name>`. Fixed settings: not privileged, read-only root file system with a 64 MiB `noexec` tmpfs at `/tmp`, `cap_drop ALL`, `no-new-privileges`, a non-root user, memory limit with swap off, a CPU limit, 256 processes, private IPC, no mounts, no published ports, no restart policy, no log driver (the MCP traffic would fill the disk).

**Transport:** MCPortal creates the container, attaches to it **before** it starts (so no output is lost) and speaks MCP over the multiplexed attach stream (8-byte frame header, stdout frames to the protocol, stderr frames to the server's stderr buffer and the log, frames of more than 16 MiB are an error). Closing the session half-closes stdin first.

**Lifecycle:** on demand like every stdio server (the first call or `wake_server` creates and starts it). On sleep, idle timeout, config change, reload or shutdown the container is stopped (close stdin, grace period, Docker stop) and then force-removed, also when the request context is already cancelled. A left-over container with the name **and** the label of this server (after a crash) is replaced; a container of the same name without that label is refused and never touched. If creating the container answers that the image is missing, it is pulled once and the creation is retried; if the proxy denies pulls or the pull fails, the error asks the operator to pull the digest by hand.

**Docker access:** only through its own socket proxy, `MCPORTAL_DOCKER_SANDBOX_URL` (`http://`, `https://` or `unix:///absolute/path`). It needs create rights, so it must be a separate instance from the wake proxy (`MCPORTAL_DOCKER_URL`); MCPortal refuses to start when both URLs are equal. Without the setting a `docker` server reports `config_error` and the others run. MCPortal uses only: `GET /_ping`, `POST /images/create`, `POST /containers/create`, `GET /containers/{name}/json`, `POST /containers/{name}/attach`, `/start`, `/stop`, and `DELETE /containers/{name}`.

**Threat note:** the sandbox proxy with create rights is as good as root on the host for whoever can talk to it. The stdio children share MCPortal's network namespace, so a proxy reachable over TCP is reachable for them. `mcportal doctor` warns about that and recommends a `unix://` socket that only root can open (the children run under another UID). Servers that are not trusted should not be reachable by anything that can reach the proxy.

**Tests:** The transport and the lifecycle run against a fake Docker API (`internal/testutil/fakedocker`), which keeps the tests independent of a Docker daemon.

### 12.3 Per-bot server lists (in v1)
By default every bot reaches every server. The optional top-level object `bots` limits that per bot:

```json
"bots": {
  "researcher": { "servers": ["fetch", "search"] },
  "guest":      { "servers": [] }
}
```

**Semantics:**
- A bot **without** an entry is not restricted (existing setups keep working).
- A bot **with** an entry reaches exactly the listed servers and nothing else: unknown names, servers added to `mcpServers` later and servers with a config error are closed to it until they are listed (deny by default). An empty list closes everything.
- `list_servers` omits the other servers. `list_tools`, `get_tool_schema`, `call_tool`, `wake_server`, `sleep_server`, `request_unlock` and `lock_server` for a server off the list answer exactly like for a server that does not exist (`unknown_server`, same text), so the list cannot be used to find out which servers exist. The check runs **before** anything else: a denied request never wakes a server, never opens an unlock request and is only logged (`server is not on the bot's list`, with bot and server).
- The lists are not a replacement for `unlock`: a listed server keeps its locked tools and filters.
- **Tool filters per bot.** An entry can also narrow the tools of a listed server with `tools`:

  ```json
  "researcher": {
    "servers": ["fetch", "mail"],
    "tools": {
      "mail":  { "allowTools": ["list_*", "read_*"] },
      "fetch": { "denyTools": ["fetch_raw"] }
    }
  }
  ```

  Per server `allowTools` and/or `denyTools` (same patterns as 3: an exact name or `prefix*`; at least one of them, each a non-empty list; deny wins). A tool is visible to the bot only if the server's own `allowTools`/`denyTools` **and** this filter allow it: the filter can only narrow, never bring back what the server hides. A server without an entry has no extra filter; a bot without `tools` sees what the server shows. A hidden tool does not exist for the bot: it is not in `list_tools` or the `toolCount` of `list_servers`, `get_tool_schema` and `call_tool` answer `unknown_tool` before anything is woken, checked or sent (order: bot's server list → server and bot filter → schema check → unlock gate), `request_unlock` for it answers `unknown_tool` too and creates no request, and the "did you mean" suggestions come only from visible tools. `lockedTools` in `list_servers` names only the unlock patterns that match a visible tool, and `unlockedTools` only the windows for visible tools; this holds for every server that hides tools from the bot (by its own `allowTools`/`denyTools` or by the bot's filter), and `lockedTools` is empty there while the tools are not known. `"tools": {}` is allowed and filters nothing. The operator's pages still show every tool. `tools` follows the file's hot reload like the lists.

**Strictness (fail closed):** a problem inside one entry (unknown field such as the typo `server`, missing or malformed `servers`, an empty name, or a mistake in `tools`: an unknown field, a pattern that is neither a name nor `prefix*`, an empty list, an entry without a rule, a server or a field listed twice, or a server that is not in `servers`: a typo such as `mial` must not leave the bot every tool of `mail`) puts **that bot** out of service: it gets no servers, and the config gets a warning `bots.<bot>: …; the bot gets no servers`. A `bots` value that is not an object, or a bot name that is not a valid bot name (`a-z`, `0-9`, `_`, `-`, at most 64 characters, so `Alpha` is rejected), makes the whole config invalid: at start MCPortal does not run, on reload the previous config stays active. A listed server that does not exist is a warning (it may be added later; it stays on the list). A server in `tools` that is listed in `servers` but does not exist yet only has the warning of the list. `mcportal serve` additionally logs a warning for every bot in `bots` that has no active token (usually a typo in the name).

**Hot reload:** the lists are part of `mcp.json` and follow the file's reload; they take effect for the next request, also on sessions that are already open, and before the servers of the new config are started or stopped.

### 12.4 Probes and metrics (in v1)
**Probes**: open (no sign-in), JSON, `Cache-Control: no-store`, no details.

| Endpoint | Answer |
|---|---|
| `GET /livez` | always `200 {"status":"ok"}` while the process serves HTTP |
| `GET /healthz` | deprecated alias of `/livez` |
| `GET /readyz` | `200 {"status":"ok"}` once the servers of the config exist **and** the database answers a ping within 2 s, otherwise `503 {"status":"not ready"}` |
| `GET /version` | `200 {"version":"<version>"}` |

The container `HEALTHCHECK` (`mcportal healthcheck`) asks `/livez`. `/health` stays as before (with a bot token it lists the servers the bot may use).

**Metrics** in the Prometheus text format (0.0.4) on `GET /metrics`, **off by default**:
- `MCPORTAL_METRICS_TOKEN` (min. 16 printable characters, `_FILE` allowed) turns it on at `/metrics` of the main address; scrapers send `Authorization: Bearer <token>`. Anything else is `401`, compared in constant time.
- `MCPORTAL_METRICS_LISTEN` (`host:port`) serves `/metrics` **only** on that extra address (nothing else is served there, and the main address answers 404). The token is optional there; without one on a non-loopback address the start log warns. The address must differ from `MCPORTAL_LISTEN`.
- Without either variable there is no `/metrics`.

| Metric | Type | Labels |
|---|---|---|
| `mcportal_tool_calls_total` | counter | `server`, `tool`, `outcome` |
| `mcportal_tool_call_duration_seconds` | histogram | `server` |
| `mcportal_secret_findings_total` | counter (calls in which a server with `secretScan` found a secret, 12.11) | `server`, `direction` (`arguments`, `result`), `action` (`warn`, `block`) |
| `mcportal_server_status` | gauge (1 for the current status) | `server`, `status` |
| `mcportal_server_memory_bytes` | gauge (resident memory of the process tree of a running stdio server; absent otherwise, 12.8) | `server` |
| `mcportal_build_info` | gauge (always 1) | `version` |
| `metrics_series_dropped_total` | counter | none |

**Labels stay small and safe:** `server` is a server of the config or `unknown`; `tool` is a tool that server really has (and that the filters allow) or `unknown`; `outcome` is `ok`, `tool_error` (the upstream tool reported an error), `denied` (server not on the bot's list, 12.3) or one of the error codes of the meta-tools (`rate_limited` for a call over its limit, 12.9; `secret_detected` for a call that 12.11 refused or a result it withheld). Whatever a bot sends (made-up server or tool names, arguments, results), bot names and tokens never become a label value. Each metric keeps at most 1,000 series; the rest is dropped and counted in `metrics_series_dropped_total`.

**Reuse:** the exporter is the package `internal/metrics` (standard library only, no knowledge of MCPortal: counter, histogram, gauge function, bearer-protected handler). The wiring (names, labels, settings) is in `cmd/mcportal/metrics.go` and `internal/web/health.go`.

### 12.5 Signed events (in v1)
Optional webhooks about what happens in MCPortal. Off until the top-level `events` object of `mcp.json` has a receiver; the receivers reload with the file.

```json
{"events": {"ops": {"url": "https://hooks.example.com/mcportal", "secret": "${EVENTS_SECRET}",
                    "events": ["server_down", "server_up"], "timeoutSeconds": 5, "retries": 3}}}
```

| Field | Meaning |
|---|---|
| key (`ops`) | receiver name, `a-z0-9_-`, at most 32 characters; used in logs and metrics |
| `url` | `https`; `http` only for `localhost` and loopback addresses; no credentials or fragment; `${VAR}` allowed |
| `secret` | signing secret, at least 16 characters; `${VAR}` allowed |
| `events` | optional list of event types; default all |
| `bots` | optional list of bot names (`a-z0-9_-`, at most 64 characters); only events whose `data.bot` is in the list; default all |
| `servers` | optional list of server names (as in `mcpServers`); only events whose `data.server` is in the list; default all |
| `headers` | optional object of fixed request headers, for example `{"Authorization": "Bearer ${HOOK_KEY}"}`; values may use `${VAR}`; default none (see below) |
| `timeoutSeconds` | per attempt, 1 to 30, default 5 |
| `retries` | repeats after a failed first attempt, 0 to 5, default 3 |

A problem inside one receiver (unknown field, bad URL, short secret, missing variable, an empty, invalid or duplicated name in `bots` or `servers`, a bad `headers` entry) switches only that receiver off with a warning that names no URL or secret; an `events` value that is not an object makes the whole file invalid (a reload keeps the previous config).

**Filters:** a receiver takes an event when its type is in `events` (if given) **and** `data.bot` is in `bots` (if given) **and** `data.server` is in `servers` (if given); names are compared exactly. An event whose data lacks the field does not match a filter on that field. So a `bots` filter never matches `server_down`, `server_up` and `tool_changed`, which are about a server and carry no bot, while every event carries a `server`, so a `servers` filter also matches the server events of that server. A `bots` filter together with an `events` list of server events only could never match; that receiver is switched off with a warning instead of staying silent. A server in `servers` that the file does not define keeps the receiver on and warns (a typo would otherwise match nothing, a server added later is fine). The filters are part of the receiver: a reload that changes them replaces the receiver, and what is still queued for the old one is dropped (and counted). There is deliberately no filter on `kind`, `tool`, `via` or `revoked_by`: the event type already tells grant, expiry and revocation apart, `via` only says where the operator clicked, and a receiver that wants less than "all unlocks of this bot" can drop the rest itself; each further filter is one more way to miss an event silently.

| Event | When | `data` |
|---|---|---|
| `server_down` | a server failed (connection lost or not startable) | `server`, `status`, `previous` |
| `server_up` | a server that was down is up again; waking an on-demand server is not a recovery | `server`, `status`, `previous` |
| `unlock_granted` | a grant was created (decision on the page, approk, or `mcportal unlock`) | `bot`, `server`, `kind` (`window` or `once`), `tool`, `via`, `expires_at` |
| `unlock_expired` | a grant ran out and was swept | `bot`, `server`, `kind`, `tool` |
| `unlock_revoked` | a grant was removed (Lock now, `mcportal lock`, revoked token) | `bot`, `server`, `kind`, `tool`, `revoked_by` |
| `secret_detected` | a call to a server with `secretScan` had a secret in its arguments or in its result (12.11); at most one per minute for the same bot, server, tool, direction and action | `bot`, `server`, `tool` (a tool the server lists, otherwise `""`), `direction` (`arguments` or `result`), `action` (`warn` or `block`), `count`, `findings` (at most 20 of `{kind, path, offset}`), `suppressed` (findings of that kind held back since the last event) |
| `tool_changed` | after a connect, a server with `pinTools` lists a tool that differs from its approval or a tool that is not approved (12.10) | `server`, `changed` (names of approved tools whose definition changed), `new` (names of tools without approval), `pending` (how many in all) |

Only the process that runs `mcportal serve` emits events. Changes the command line makes in its own process (`mcportal unlock`, `mcportal lock`, `mcportal token revoke`) change the database but are not seen by the running server, so they send nothing there; grants that ran out are swept, and reported, by the server.

**Fixed headers:** some endpoints (for example the webhook trigger of a bot platform) accept only `Authorization: Bearer <key>` and do not verify `X-Mcportal-Signature`. `headers` adds such headers to every delivery of the receiver; the signature headers are sent as well. Rules, checked after `${VAR}` expansion: at most 8 headers; a name is an HTTP token (letters, digits and ``!#$%&'*+-.^_`|~``, at most 64 characters) and is not case-sensitive (`authorization` and `Authorization` are one name, listed twice is an error); a value is a non-empty string of at most 4096 bytes without control characters (so no CR or LF, which a secret read from a file often ends with), and without a leading or trailing space or tab. The names MCPortal sets itself are refused: every `X-Mcportal-*`, `Content-Type`, `Content-Length`, `Host`, `User-Agent`, `Transfer-Encoding`, `Connection`, `Keep-Alive`, `Upgrade`, `TE`, `Trailer` and `Expect`. The values are secrets: they never reach a log line, a warning, an error, a metric, the status page or the audit log (a warning names the problem and a valid header name, never a value), and a reload that changes them replaces the receiver like any other change (what is queued for the old one is dropped and counted). Even if one of the reserved names got through, the headers MCPortal sets are written after the fixed ones and win. `${VAR}` is the only way to keep a key out of `mcp.json`; the file holds the other secrets too and should not be readable by others (the permission check of the config file applies).

**Delivery:** `POST` with `Content-Type: application/json` and the body `{"id":"evt_…","type":"…","created_at":"<RFC 3339, UTC>","data":{…}}`. Headers: `X-Mcportal-Event` (type), `X-Mcportal-Delivery` (the `id`, the same for every retry, so a receiver can drop duplicates) and `X-Mcportal-Signature: t=<unix>,v1=<hex>`, with `v1 = HMAC-SHA256(secret, t + "." + body)` - a Stripe-style scheme (`t=…,v1=…`) that webhook endpoints of automation and bot platforms verify; a test pins one known vector. A receiver should refuse a timestamp older than 5 minutes and compare in constant time (`approk.Verify` does both). Success is any `2xx`; `408`, `429`, `5xx` and network errors are retried after 1 s, 2 s, 4 s and so on (at most 30 s between attempts); other statuses (including redirects, which are never followed) are final. Delivery is at least once.

**Never in the way:** emitting an event only puts it into a queue (256 per receiver) and returns. A slow or dead receiver fills only its own queue; further events for it are dropped, counted and logged once. On shutdown, queued events get 5 s. Events are not stored: a restart loses what is still queued.

Metric: `mcportal_event_deliveries_total{receiver,outcome}` (`delivered`, `failed`, `dropped`) when metrics are on. URLs, secrets, argument hashes, arguments and results never reach a log line, an error, a metric or a payload.

**Reuse:** `internal/events` imports only the standard library (dispatcher, queue, retries, signing); the wiring is `cmd/mcportal/events.go`, `internal/config/events.go` and the status and grant callbacks (`supervisor.Options.OnStatus`, `store.SetGrantObserver`).

### 12.6 Startup provisioning (in v1)
So that an operator can hand credentials to a container as files (container secrets, a mounted directory) without running a command in it or copying a value out of it, `mcportal serve` creates the operator password and the bots' tokens at start from files. It is the `_FILE` idea of 3.3 for the two kinds of credential that live in the database.

**Config.**

| Where | Key | Meaning |
|---|---|---|
| env | `MCPORTAL_OPERATOR_PASSWORD_FILE` | absolute path of a file with the operator password (12 to 1024 characters, like `mcportal passwd`) |
| `mcp.json` | `provision.bots.<bot>.tokenFile` | absolute path of a file with the token of bot `<bot>` |

```json
{"mcpServers": {"…": {}}, "provision": {"bots": {"alpha": {"tokenFile": "/run/secrets/alpha_token"}}}}
```

Only the `_FILE` form exists: there is no variable that takes the value itself, because a value in the environment is visible in `docker inspect` and to every process of the container. A bot name follows the rules of 6 (`a-z0-9_-`, at most 64 characters). A token is `mcp_` plus 43 URL-safe base64 characters (32 random bytes), for example `printf 'mcp_%s' "$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n')"`;

**Rules.**
- **Only ever create.** The operator password is set only when none exists. A bot is created only when its name is not in the table. An existing password, an existing bot (with the same or another token) and a revoked bot are left as they are, so the same files work at every start and never undo what `mcportal passwd`, `mcportal token rotate` or `mcportal token revoke` did. There is no rotation by file, and no import of a file token for an existing bot: to change a credential, use the CLI. A file whose content differs from what is stored is **not** applied; for a bot, the start log says so (`warn`), because that token would not work.
- **Idempotent.** A second start with the same files changes nothing and writes nothing to the audit log. The first creation is audited with the actor `provision`; existing entries are logged at `info` (`operator password already set, skipping`, `bot already exists, skipping`).
- **All or nothing.** All files are read and checked first. If any is missing, unreadable, not a regular file, larger than 4 KiB, empty or whitespace only, has more than one line, is no valid password or token, or if two bots have the same token, `serve` refuses to start (exit 1) and the error lists every problem; nothing has been created then. A trailing newline is removed, nothing else is trimmed.
- **At start only.** Changes to `provision` in a reloaded `mcp.json` apply at the next start. The reload itself ignores the block.
- **No secret in any output.** Logs, errors, `validate` and `doctor` name the setting and the path of a file, and the problem, never the content or any part of a token. A path is not a secret.
- **Permissions.** A secret file that every user can read (mode `0004`), or that the stdio servers can read (owned by `MCPORTAL_CHILD_UID`, or readable by `MCPORTAL_CHILD_GID`), gives a warning at start, in `validate` and in `doctor`; the file is still used. The hint is mode `0400`, owned by root.

`mcportal validate` reads the files too and reports a problem as `error   provision <setting>: <problem>` (exit code 1) and a permission finding as a warning; `mcportal doctor` shows one `provisioning` line per finding (`FAIL` for a problem, `warn` for permissions, `ok` when all files are usable and private). Neither starts anything or changes the database.

**Reuse:** the wiring is `cmd/mcportal/serve.go`; `internal/provision` imports `internal/auth` (password and token format) and `internal/store` (`InitPassword`, `EnsureClient`), and the config shape is `internal/config/provision.go`.

### 12.7 Fixed packages (in v1)
`npx -y pkg@1.2.3` and `uvx pkg==1.2.3` fetch at every start (the first one after a restart, or whenever the cache is gone), start a wrapper process in front of the server, and resolve the dependencies of the package anew each time: two starts can run different code, a start needs the network, and every server carries an `npm` or `uv` process on top of its own. A server with `package` is installed once and started directly.

**Config.**
```json
"github": {"package": "npm:@modelcontextprotocol/server-github@2025.4.8", "env": {"GITHUB_TOKEN": "${GITHUB_TOKEN}"}},
"fetch":  {"package": "pypi:mcp-server-fetch==2025.4.7", "python": "3.13", "args": ["--ignore-robots-txt"]},
"files":  {"package": "npm:@scope/cli-tool@1.0.0", "bin": "tool-mcp"}
```
- `package` is `npm:<name>@<version>` or `pypi:<name>==<version>`. The version is exact: a range, a tag (`latest`), no version or build metadata is a `config_error`. No `command` next to it (`config_error`); `args` and `env` (with `${VAR}`, 3.2) work as for a stdio server and `args` follow the executable.
- `bin` picks the executable when there are several. Without it: the one named like the package (for `@scope/name` the part after the slash), else the only one, else `config_error` at the first start that lists the choices. `python` is only for `pypi:` and is `3.x` or `3.x.y`; without it `UV_PYTHON` of MCPortal's environment, else `3.12`.
- Changing `package`, `bin` or `python` restarts the server on reload (3.4). The tool snapshot is keyed by the start parameters like for any server.

**Where.** `MCPORTAL_PACKAGES` (default `/packages`), one directory per package, version and, for PyPI, interpreter: `npm/<name>@<version>/` (`/` in a scoped name becomes `+`) with `node_modules`, `pypi/<name>==<version>-python<x.y>/` with a virtual environment. Servers with the same package (and interpreter) share one install; two versions of a package can be installed side by side. The install directory is created by MCPortal (root-owned, the top directory 0755 after the install) and filled by the installer under the servers' UID, because MCPortal in the image has no `CAP_CHOWN` or `CAP_DAC_OVERRIDE`: the installed files belong to that UID, like the files in `/cache`, so a server could change its own installed code (the lock hashes are checked at install, not at every start); the volume itself is not writable for the servers, so a server cannot add packages or change the lock file. A file `.mcportal-installed` is written last; a directory without it is an interrupted install and is deleted and redone.

**Installing.** At `serve` start, and after each reload, MCPortal installs the packages of all served servers one after the other in the background, so that the first call does not wait. A start that needs a package waits for its install, within the start budget (4.2); an install that takes longer carries on and the start fails with `server_down` and the cause "still being installed, try again in a moment". An install belongs to MCPortal, not to the caller: it ends at shutdown or after 10 minutes, not when a call gives up. A failed install is logged (the tail of the installer's output, never the environment) and tried again at the next start of a server that needs it. Only one install runs at a time, between the server and the command line as well (a lock file in the directory).
- npm: `npm install` with a `package.json` that names the package, or `npm ci` when the lock has an entry. Install scripts of the package and its dependencies run, as with `npx`, but as the servers' UID, with the same restricted environment plus proxy and registry settings; no secret of MCPortal or of a server's `env` is in it.
- PyPI: `uv venv --python <x.y>`, then the requirements are resolved for all platforms with every file hash (`uv pip compile --universal --generate-hashes`), or taken from the lock, and installed with `uv pip install --require-hashes --no-deps --compile-bytecode`. The interpreter must exist (`UV_PYTHON_DOWNLOADS=never`, so a start never depends on a download that would land in a directory that is gone after a restart): the image has 3.12 and 3.13 with their standard library compiled; another one fails with a message that says so. The bytecode of the package is compiled at install, so the first start does not.

**Lock file.** `MCPORTAL_PACKAGES_LOCK`, JSON `{"version": 1, "packages": {<key>: {"resolved", "sha256"}}}` with the key `npm:<name>@<version>` or `pypi:<name>==<version>@python<x.y>`. `resolved` is the whole dependency tree as the installer pinned it: the `package-lock.json` (every dependency with its integrity hash) or the requirements with all file hashes; `sha256` is the hash of that text. The first install of a package resolves it and records the entry (trust on first use); every later install of it, on this or another host, installs exactly that tree and checks every hash (`npm ci`, `--require-hashes`), and refuses when the result differs from the entry. A lock file that was changed by hand or damaged is refused (`package lock`, naming the entry) rather than used. An install without a lock entry whose files are present (the lock file was lost) is recorded from those files instead of downloaded again. Put the lock file under version control or into the backup next to `mcp.json`; the install directories can always be rebuilt from it.

**Commands.** `mcportal packages install [server...]` installs ahead of time (an image build, a deployment) and checks that the executable resolves; `packages list` shows the state per server; `packages prune [--dry-run]` removes install directories that no server of the config uses (lock entries stay, so that a removed version can be installed again from the same hashes). `mcportal update [--install] [server...]` asks the registries for the newest stable version and prints it next to the configured one together with the line to change; with `--install` it installs the new version next to the old one. MCPortal never edits `mcp.json`: to switch, change the line, and the reload restarts the server on files that are already there; to go back, change it back, because the old version stays installed until `prune`.

**Doctor and validate.** `mcportal doctor` reports the packages directory (missing: info; writable for the servers or not readable for them: warning). `mcportal validate` reports an invalid `package`, `bin` or `python` as the error of the server.

**Tests.** The spec parser (exact versions only), the config fields and their errors, the installer with fake `npm` and `uv` runners (install once, shared by concurrent callers, from the lock, a result that differs from the lock, a hand-edited lock, an interrupted install, a caller that gives up, cancellation), executable selection, the hand-over, the connector, and `serve` with a package server that is started from the installed files. The container test installs a PyPI and an npm package in the image and checks that the servers run as the servers' UID as the packages' own executables and that `/packages` is not writable for them.


### 12.8 Memory and CPU per server (in v1)
The status shows how much memory a running stdio server uses, so that the effect of fixed packages (12.7) and of servers that stay awake can be seen without logging in to the host.

- **What.** `memoryBytes`: the resident set size (RSS) of the server's process and of all its descendants, in bytes. Descendants are found through the parent links in `/proc/<pid>/stat` and through the process group that the child was started in (it is its own group leader), so that a process whose parent exited and that was reparented is still counted while it stays in the group. Shared pages are counted for every process that maps them, as with `ps`.
- **When it is there.** Only for a stdio server that is running (`up`, or `starting` once the child exists), and only on Linux with a readable `/proc`. HTTP servers, docker servers (they run in another container), sleeping, stopped and failed servers, and platforms without `/proc` have no value: the field is absent, never `0` and never an error.
- **Where.** `list_servers` (per server), the answers of `wake_server` and `sleep_server`, `GET /health` with a bot token (per server; without a token `/health` stays `{"status":"ok"}`), and `/metrics` as `mcportal_server_memory_bytes{server}`. `cpuPercent` is in the same places, and in `/metrics` as `mcportal_server_cpu_percent{server}`. The status page `/servers` (9.1) shows both, memory human readable and CPU in percent, "-" where there is no value, next to kind, status, uptime, tool count and last error.
- **CPU.** `cpuPercent`: the CPU time of the same process tree (user and system time, including children that ended, which the kernel adds to their parent), in percent of one core like `top` (100 means one core busy). It is the difference of the CPU times between two status requests divided by the time between them, so the first request after a start has no value, and neither has a request less than half a second after the previous one (too short to be meaningful; the older sample stays the reference) or the first request after a server restarted. The previous sample is kept per server in memory; nothing runs in the background.
- **Cost.** Nothing is polled or cached: `/proc` is read only when one of these is asked for, one directory listing plus two small files per process, and the result is dropped afterwards.
- **Tests.** The CPU time sum and the percentage between samples (first sample, short interval, restart, server gone) on a made-up `/proc`, the status page (login required, rows, escaping, empty state, live fragment, navigation), the tree sum on a made-up `/proc` (children, grandchildren, reparented members of the group, a descendant in its own group, unrelated processes, names with spaces and parentheses), a real process, the supervisor with a real stdio child (memory while it runs, none while it sleeps, none for HTTP), `list_servers`, `wake_server` and `sleep_server`, and `/health` and `/metrics` through `serve`.

---

### 12.9 Call limit per tool (in v1.1)
A limit on how often one bot may call one tool, to keep a loop or a faulty bot from doing harm in bulk (a mail tool that sends a thousand mails). It is off by default: a server without `rateLimit` behaves exactly as before.

- **Config.** `rateLimit` of a server maps an **exact tool name** to `{"calls": N, "perMinutes": M}`: at most `N` calls (1–1000) within any `M` minutes (1–10080, one week). No pattern (`send_*` and `*` are refused; each tool has its own counter), no default, nothing to inherit. Example: `"rateLimit": {"send_mail": {"calls": 3, "perMinutes": 60}}`.
- **Fail closed.** Anything that is not exactly this puts the server out of service (`config_error`, the message names the problem and no value): an unknown field, a missing or out-of-range number, a fraction (`3.0` too), an empty object, a tool listed twice, a pattern, and a server field that is a misspelling of `rateLimit` (`ratelimit`, `rateLimits`, `rate_limit`, ...), because the tool would otherwise run without the limit the operator asked for. Other servers are not affected.
- **Counter.** Sliding window, kept per **bot, server and tool**: a call is allowed if the bot made fewer than `calls` calls to this tool of this server in the last `perMinutes` minutes. A bot's calls never count against another bot, and a tool without a limit is never counted. Concurrent calls are counted atomically (never more than `calls` slots in a window). The counter keeps the time of each call: up to 1,000 timestamps per counter (the newest), and only calls younger than a week (the longest window, so that a reload can lengthen the window and still see the calls). Only tools with a configured limit are counted, so the number of counters is bounded by the config times the number of bots; a counter that is never used again stays in memory until MCPortal restarts (a few kilobytes at most).
- **What counts.** A call that passes the checks of 5.3 and is forwarded to the server, whatever the server answers (a tool error, a timeout and a lost connection count: the call may have had its effect). This is deliberate and also holds when the call never reached the tool because the server was down (`server_down`) or did not start in time (`wake_timeout`): such a call uses one slot, so a server that is down empties the budget of a bot that keeps trying, until the window has moved on, the config is reloaded (a changed limit judges the counted calls anew; it does not forget them) or MCPortal restarts (which resets every counter). A call that is refused before (unknown server or tool, tool hidden from the bot, arguments that do not fit the schema, over the limit itself) is **not** counted, and neither is one that the unlock gate refuses (locked, pending, denied, cool-down): it is counted when it arrives and given back when the gate refuses it, so a bot that waits for an approval loses no call, and an approved single call is never lost to a limit.
- **Over the limit.** The call is refused with `rate_limited` and a message that names the tool, the server, the limit and the seconds until a call is allowed again, never an argument value; the structured content has `retryAfterSeconds`. The server is not woken, no unlock request is created and no approval is used. A refused call is not counted, so retrying does not keep the limit closed. `/metrics` counts it with `outcome="rate_limited"`; the log has an entry with bot, server and tool (no arguments).
- **Reload and restart.** The counters live in memory only. A **config reload** keeps them (a change of `rateLimit` takes effect at once, without restarting the server) and judges the calls already counted by the new limit: raising `calls` or `perMinutes` opens slots, lowering below the counted calls closes the tool until the window has moved on, removing the limit lifts it. A **restart of MCPortal** empties every counter, so a bot that has used up its limit can call again; a limit is protection against loops, not a quota to rely on across restarts. Sleeping, waking or restarting a server does not change the counters, and calls older than a week are always forgotten.
- **Tests.** The window (edges, retry time, refusals not counted), release, changed limits, bounded memory, invalid limits, concurrency with `-race`; the config (every mistake, misspelt field, hot reload without restart); through the hub: refusal and message without values, per bot, per tool, order (list, filter, schema before the limit; limit before the gate; refund when the gate refuses), reload, concurrency, metrics outcome, a limit without a bot.

### 12.10 Tool pinning (in v1.1)
A server can rewrite a tool after the operator has looked at it: the description of a tool is read by a model, so a changed description is a prompt injection that goes past every approval of a call. Tool pinning stores what the operator approved and serves only that. It is off by default: a server without `pinTools` behaves exactly as before.

- **Config.** `"pinTools": true` on a server (the field is validated like `rateLimit`: only `true` or `false`, a misspelling is a `config_error`). A reload applies it at once, without a restart.
- **What is pinned.** For every tool the server lists, the definition: `name`, `title`, `description`, `inputSchema`, `outputSchema` and the annotations (`readOnlyHint`, `destructiveHint`, `idempotentHint`, `openWorldHint`, `title`). `_meta` and `icons` are not part of it (a server may stamp its metadata without changing what the tool is). The definition is written as canonical JSON (keys sorted at every depth, no white space) and hashed with SHA-256 over a fixed prefix that carries the format version (`mcportal tool pin v1`). The hash covers the text as the server sent it; there is deliberately no way to ignore parts of a description: a description that changes by itself (a timestamp, a counter) makes that tool "changed" at every connect, and such a server should not be pinned (or the tool should be hidden with `denyTools`).
- **Only tools the server's own filter lets through** are pinned (`allowTools`/`denyTools`): a tool that no bot can call needs no approval.
- **States of a tool** (`mcportal pin list`): `approved` (listed as approved), `changed` (approved, but the server lists another definition), `new` (no approval) and `gone` (approved, no longer listed; it stays approved and applies again if the server lists the same definition).
- **What a bot sees.** An `approved` tool as the server lists it (it is the same bytes). A `changed` tool as it was **approved**: description, schemas and annotations of the approved definition, with `changePending: true` in `list_tools` and `get_tool_schema`; the new definition reaches no answer, no log line and no event. The arguments of a call are checked against the approved `inputSchema` (5.2), and the lock decision, the retry rule and the call limit see the approved definition. One exception, which only locks more: a changed tool counts as read-only only if the approved definition **and** the server's current one both claim `readOnlyHint: true` without `destructiveHint: true`; the answer shows the approved annotations with `readOnlyHint` cleared when the current one does not claim it. So a change cannot open a tool that `lockUnlessReadOnly` locks, and a tool approved as writing does not become retryable. A `new` tool does not exist for the bot: not in `list_tools` or `toolCount`, `unknown_tool` for `get_tool_schema`, `call_tool` and `request_unlock`, no suggestion in "did you mean", and nothing is forwarded to the server. `list_servers` says `pinned` and `pendingTools` (a count, no names, and only of tools that the bot's own tool filter, 12.3, lets it see) so that the bot can tell the operator.
- **A call is never decided on an unseen list.** For a pinned server whose tools are not known yet (it never ran and no snapshot exists), `call_tool` reads the list first (this wakes the server, like `list_tools`) and decides on it. A server without `pinTools` keeps the behaviour of 5.2 (no schema check and no wake for the check while its tools are unknown).
- **A call is checked again on the session it goes to.** The hub decides (filter, schema check, call limit, unlock gate, `readOnlyHint`) on the list it knows, which for a sleeping server is the one of its last session; waking the server for the call can bring a new list. For a pinned server `Supervisor.Call` therefore looks at the session it has acquired before it sends anything: if the tool is no longer served there (dropped, or approval revoked meanwhile), or its served definition (name, title, description, schemas, annotations, as of 12.10 "What a bot sees") differs from the one the hub decided on, the call is **not sent**. The bot gets the error `tools_changed` ("the tools of server S changed while it started, so the call was not sent; call it again and it is checked against the new list"), and the list of the new session is stored, so the repeated call is decided on it (for example now locked, because the tool lost its `readOnlyHint`). The gate still runs before the wake and nothing is woken for a decision. If the retry of a read-only call after a broken connection lands on such a session, the answer is the usual "may have run" error, since the first attempt was sent. If the approvals cannot be read at that point the call fails with `config_error`.
- **The baseline is confirmed, not assumed.** Turning `pinTools` on approves nothing: until the operator has approved a tool, the server serves none. There is no trust on first use. The approval is the operator's decision on the definition that the server lists now, shown by `mcportal pin show` (the approved and the listed definition side by side, with a line diff of what changed).
- **Approvals.** Table `tool_pins` (server, tool, hash, definition, time, who). `mcportal pin list [--server S]` lists what the pinned servers list against the approvals; `pin show --server S --tool T` prints a tool (text written by the server is printed with invisible and direction-changing characters and escape sequences written out as `\uXXXX`); `pin approve --server S --tool T [--hash H]` approves what the server lists now (with `--hash`, only if that is still the definition with this hash, given whole as `pin show` prints it, 64 hex digits; a prefix is refused, because the server knows the definition that is being read and could search for a second one with the same short start, so the decision is about what was read); `pin approve --server S --all` approves everything that waits; `pin revoke --server S [--tool T]` takes approvals back (the tool is `new` again). Every approval and revocation is an audit entry (`pin_approved` with the new hash and the replaced one, `pin_revoked`). The CLI reads what the server lists from the tool list that MCPortal stored at its last connect (`tool_snapshots`), so it needs a server that has run once; it writes the database directly, and the running server reads the approvals on every request, so a decision takes effect at once, without reload or restart. If the approvals cannot be read, or no store is configured, no tool is served (fail closed); `list_servers` shows an error and `list_tools`, `get_tool_schema` and `call_tool` answer `config_error` (a bot can tell a fault from a server without tools). The store checks the hash against the definition when it writes an approval, and refuses to read a row whose hash is not the hash of its definition (a damaged database): the server is out of service until `pin revoke` removes that row.
- **A name that the server lists twice** with different definitions is shown as such (`pin show`), is never approved (`pin approve` refuses it, also with `--all`) and stays `new` or `changed`; the first definition that differs is the one that is shown. It is approved again after the server lists the name once, or twice with the same definition.
- **What an approval is bound to.** An approval belongs to the server name and the tool name, **not** to the start parameters (`command`, `args`, `image`, `url`). If the operator points a pinned server at another program, tools of the same name that the new program lists are `approved` at once if their definitions are the same, and `changed` if not. After changing `command`, `image` or `url` of a pinned server, run `mcportal pin revoke --server S` and approve again.
- **When a change is noticed.** Tool lists are read when a server connects (start, wake, reconnect, reload with a restart); MCPortal does not follow `notifications/tools/list_changed` today, so a change shows from the next connect. What is shown to bots is decided on every request from the stored approvals and the last list, never from a cache.
- **Event `tool_changed` and log.** After a connect that lists something that differs, MCPortal logs a warning (server and counts) and emits `tool_changed` (12.5) with the names (plain identifiers of at most 128 characters, at most 50 per list; other names are only counted in `pending`; never a description or a schema, because an event goes to a webhook that may feed a model). It is sent only for what was not reported at an earlier connect of the same run (a server that sleeps and wakes with the same change does not repeat it; a restart of MCPortal reports once more), and not while nothing has been approved yet (the baseline waiting is no change; the start log and a warning say so). A server that lists a different text on every connect (a random description) produces one event per connect, limited by the reconnect back-off; the same change is not reported twice in one run. The `pin` command changes the database in its own process and sends no event.
- **Not covered.** Pinning compares what a server says about a tool, not what the tool does: a server that keeps its description and changes its behaviour is not noticed, and the operator's approval of a call (7) is still the control for what a locked tool does. A `changed` tool stays callable: the server then runs its new logic behind the approved description and schema (availability over blocking; a stricter mode that refuses `changed` tools is possible later). A server that is not trusted should be locked (`unlock`) and limited (`rateLimit`) as well. There is no web page for the approval yet; the CLI is the way, and the event tells when to use it.
- **Tests.** Hash and canonical form (every field of the definition, key order, `_meta` and `icons` ignored, round trip), states (a name listed twice, a tool that cannot be hashed, filtered tools), the view (new tool left out, changed tool as approved, read-only rule, no shared state), the store (approve, replace, revoke, audit, hash must match the definition, damaged row), the config (values, misspellings, reload), the supervisor (served tools, approval takes effect at once, fail closed without a store or with a read error (`list_tools` reports it), a call is not sent to a session whose tool changed while the server slept or is no longer approved, tools read first, `OnTools`, retry rule), the hub as a regression for the rewrite of an approved tool (nothing of the new definition in any answer, the old schema checks the call, a call to a tool that is not approved is never forwarded, also with unknown tools), the lock rule, the whole path of a server that drops `readOnlyHint` while asleep (not sent, then locked), the count per bot filter, the watcher (baseline, change, once only, names, no description), the `pin` command (list, show, approve with the whole hash and refusals of prefixes, a name listed twice, revoke, errors, usage) and the whole path through `mcportal serve`.

### 12.11 Secret detection (in v1.1)
A model that is given a token or a key may pass it on to a server that should never see it, or a server may hand one back. Secret detection looks for what looks like a secret in the arguments of a call and in its result, reports it and, if the operator wants, refuses it. It is off by default: a server without `secretScan` behaves exactly as before. It is a safety net against accidents, not a barrier against someone who wants to get a secret through (see "Not covered").

- **Config.** `secretScan` on a server: `true` (warn about arguments and results), `"warn"` or `"block"` (both directions), or an object `{"arguments": mode, "results": mode}` with the modes `"off"`, `"warn"` and `"block"` (a direction that is missing is off). Example: `"secretScan": {"arguments": "block", "results": "warn"}` refuses a call that carries a key and only reports one that comes back. The setting is read for every call, so a reload applies it at once, without a restart of the server.
- **Fail closed.** Anything that is not exactly this puts the server out of service (`config_error`, the message names the problem and no value): another word, a number, an empty object, an unknown field, a field listed twice, and a server field that is a misspelling of `secretScan` (`secretscan`, `secret_scan`, `secretScanning`, `secretDetection`, `scanSecrets`, ...), because the server would otherwise run unscanned when the operator asked for a scan.
- **What is found.** Strings of the JSON, after decoding (a secret written with `\uXXXX` escapes is found like any other), and the keys of objects. Only things that have a form of their own: the access tokens and keys of common services (AWS access key IDs, GitHub, GitLab, Slack, Stripe, Google, OpenAI/Anthropic-style `sk-` keys, npm, PyPI, Hugging Face, SendGrid and others, the token of an MCPortal bot), private key blocks (`-----BEGIN ... PRIVATE KEY-----`), JWTs, URLs with a password (`scheme://user:password@host`), and `Authorization: Basic ...` and `Bearer ...` values. The list of kinds is `secretscan.Kinds()`. Nothing is guessed from the entropy of a string or from the name of a field (`password`, `token`): that finds too much that is not a secret. Placeholders in documentation (`user:password@host`, `Bearer <your 20 character token>`) can match; that is why the first mode is to warn.
- **Arguments.** Scanned after the filter and the schema check and before the call limit and the unlock gate (5.3), on the canonical form that the server receives. The tool name is scanned too, because a server whose tools are not known yet receives it unchecked. In `block` mode the call is refused with `secret_detected` and a message that names the kinds and positions (`github-token at arguments.text`), never the value; nothing reaches the server, and it is not woken for the scan. One exception comes from tool pinning (12.10): for a pinned server whose tools are not known yet, `call_tool` reads the list first (which wakes the server), because only then is it known whether the tool exists for the bot; a tool the operator has not approved answers `unknown_tool` (not `secret_detected`), and the scan follows the list. In `warn` mode the call goes on, and the finding is reported when the call is about to be sent: after the limit and the gate let it pass (a call that they stop is not reported), and before the server is reached, so a call that then fails (server down, timeout) has been reported.
- **Results.** Scanned after the call, on the whole result as the bot would receive it: every content item (text, embedded resources, resource links), `structuredContent`, `_meta`, the other fields, and the message of an error that the server sent. The parts are scanned one by one, each as a document of its own with its own limit (so `structuredContent`, which often says what a text item says, does not use up the limit of that item). Binary data is left out: the `data` of image and audio content and the `blob` of an embedded resource are base64 that is not decoded, so they neither count against the limit nor are scanned (a screenshot is not a `scan-limit`). In `block` mode the result is replaced by `secret_detected` (the message names the kinds only, and says that the tool has already run: a result can only be withheld after the call, so the call's effect on the server stays). In `warn` mode the result is passed on unchanged.
- **Reports.** Every finding is logged (bot, server, tool, direction, action, count and kinds, never a value or a position that contains one), counted in `mcportal_secret_findings_total` and, for a blocked call, in `mcportal_tool_calls_total` with `outcome="secret_detected"`. The audit log gets `secret_warned` or `secret_blocked` (7.3) and the event `secret_detected` (12.5) is emitted. Both carry the kind, the **position** (`kind@path:offset`: the path into the JSON and the byte offset in that string) and the count, **never the value**. A path names an object key only if it is a plain word: letters and underscores, at most 32 characters, no digits, at most four changes from lower to upper case, and not itself a finding (otherwise `?`); it shows at most 12 levels. So neither a secret in a key nor the id of a record used as a key (hex, base62) nor a long text written by a server gets into the audit log. The tool is named in the report only if the server lists it (otherwise it is empty, which is what a call before the first start of the server looks like), so a name made up by a bot never becomes a line of the audit log or a key of the throttle. At most 10 positions go into an audit entry, 20 into an event, 50 into the report of a scan. A bot that sends a secret in a loop does not fill the audit log: the same bot, server, tool, direction and action get one entry and one event per minute, and the next one says how many were held back (`held_back=N`, `suppressed`); the metric counts every call. Writing the audit entry never decides about the call: if it fails, the failure is logged and the call is refused or passed as the mode says. The log line of a failed `call_tool` ("meta-tool failed") carries the error text of the server (cut to 500 characters); if that text looks like it contains a secret, whatever the server's setting, the line has only the kinds instead of the text.
- **Limits and fail closed.** A document (the arguments, or one part of a result) is scanned up to 8 MiB of text (all its strings and keys together), and the parts of one result up to 32 MiB together; more is a finding of its own, `scan-limit`, and a document that is not valid JSON or a part that cannot be encoded is `scan-error`. In `block` mode both are refused or withheld, in `warn` mode they are reported: what could not be read is never called clean. A scan stops after 1,000 findings. **Cost.** The expressions have no backtracking (Go's `regexp`, time in proportion to the text), and a string that has none of the literals of a rule is not given to its expression, so a large result without secrets costs a fraction of a second (6 MB of ordinary text: about 0.2 s). A text made to be slow (every prefix of every rule over and over, long runs of token characters) is the worst case: `BenchmarkScanHostile` measures 8 MiB of it at about 0.7 to 3 s on a small arm64 machine, so a server that is scanned can make one call cost a few seconds of CPU per part (up to four times that for a result of many large parts). The scan runs on the request's own goroutine; it cannot slow down other requests beyond the CPU it uses.
- **Not covered.** A secret that is encoded (base64, hex, URL encoding), split over several fields or strings, written with characters between the letters, or just a password without a form of its own is not found; binary data (images, audio, blobs, which JSON carries as base64) is neither decoded nor scanned. A secret needs the form that its rule knows: a token that carries an extra prefix or suffix is found if the form is intact (`key_ghp_...`, `ghp_..._old`), but one that is cut or changed is not. Rules for secrets with a short prefix that is also a common word (`sk-`, `hf_`, `tk_`, `SG.`, `secret_`) need the prefix at the start of a word (not after a letter or digit), and the token of a bot is only taken for one if it has exactly the shape of the tokens MCPortal makes (`mcp_` and 43 characters of base64url, the last of the 16 characters that a 32-byte value can end in) and nothing that continues it, so the name of an MCP tool (`mcp__github__...`) is not. Two consequences: a token that was made elsewhere and provisioned from a file (12.6; MCPortal accepts any 43 base64url characters there, so also a last character that a canonical encoding of 32 bytes never has) is not found if its last character is not one of the 16, and neither is a token with a `_` or `-` glued to its end (`mcp_<token>-prod`); a space, a quote, a dot or a comma after it is fine. Only `call_tool` is scanned: the `reason` of `request_unlock` (free text that the operator reads) and the descriptions and schemas that `list_tools` and `get_tool_schema` pass on are not (a server that puts a secret there is what pinning, 12.10, and the operator's trust in the server are for). The unlock request of a locked tool keeps the arguments of a single call while it is pending (the operator reads them, and approk receives them), and a call that was only **warned** about reaches the gate with them, so on a server that also has `unlock` use `block` for the arguments if a secret must never be stored or shown there. In `block` mode for results the tool has already run. A false alarm in `block` mode cannot be overridden by the bot: the operator sets the mode to `warn` or fixes the call.
- **Tests.** The scanner (every kind has a sample that is found and named, ordinary text is not, the finding names kind and position and never the value, escapes and keys, paths, overlap, limits, invalid JSON, a fuzz test); the config (every mistake, every misspelling, reload); through the hub: warn and block, each direction alone, the gate order (filter and schema first; the limit and the unlock gate after; no unlock request for a refused call), the parts of a result, an error from the server, a result that cannot be read, the tool name, no value in any message, log or event; the audit entry, the event, the metric and the throttle through `serve`.

### 12.12 Rules on the arguments of a call (in v1.1)
A lock by tool name is all or nothing: every call of `write_file` needs an approval, also the harmless one inside the working directory. An unlock **rule** locks a tool only for the calls whose arguments match, so harmless calls run and only risky ones ask. Off by default: a server without `unlock.rules` behaves exactly as before.

- **Config.** `unlock.rules` is a list of rules, each `{"tools": [pattern, ...], "when": [condition, ...]}`: a call of a tool that a pattern of `tools` matches (an exact name or `prefix*`) is **locked if every condition of `when` holds**, and then goes through the normal gate (7): a time window of the bot for the tool lets it pass, otherwise a request for exactly this call (arguments shown to the operator, approval bound to their hash) is created. A call that no rule locks passes without a request and without using up a window or an approval. Several rules are alternatives (the first that locks decides, only for the log). Example: `"unlock": {"rules": [{"tools": ["write_file", "move_file"], "when": [{"arg": "/path", "notUnder": "/files"}]}]}` locks every write outside `/files`. Without `tools` and without `lockUnlessReadOnly` the rules are the whole rule (`tools` then defaults to none instead of `["*"]`); with them the rules **add** to them: a tool that `tools` locks stays locked for every call, and `readOnlyHint` never opens a call that a rule locks. At most 32 rules of at most 8 conditions each.
- **Conditions.** A condition is `{"arg": pointer, <one comparison>}` and an optional `"ifMissing"`:
  - `arg` is an RFC 6901 JSON pointer into the arguments (`/path`, `/options/mode`, `/items/0`); the segment `*` selects every element of an array or member of an object (`/files/*/path`; at most 2 wildcards, 8 segments). The arguments are the **canonical** ones: the bytes that the server receives and that the operator approves (repeated keys, keys that differ only in case, invalid UTF-8 and unpaired surrogates are already refused, 7.2). Keys are compared exactly.
  - Comparisons: `in` / `notIn` (a value or a list of strings, `true`/`false` and whole numbers of up to 15 digits; strings are compared exactly and case-sensitively), `glob` / `notGlob` (patterns in which `*` is the only wildcard), `under` / `notUnder` (a path, or a list of paths, below which the argument lies or does not lie, see below), `exists: true|false` (the argument is present and not `null`, or absent).
  - With a list or a selection of several values, the positive comparisons (`in`, `glob`, `under`) hold if **any** argument value matches **any** listed value; the negative ones (`notIn`, `notGlob`, `notUnder`) hold if **any** argument value matches **none** of them. So `notUnder` on `/files/*/path` locks the call as soon as one path is outside, and `notIn` is an allow list.
  - `ifMissing` is `"lock"` (default) or `"pass"` and only for an argument that is absent or `null`: with `"pass"` such an argument makes the condition not hold (for a flag whose default is harmless).
- **Fail closed.** A rule exists to lock, so everything that cannot be decided counts as **the condition holds**: an argument that is missing (unless `ifMissing: "pass"`), `null`, of another type than the comparison needs (a number where a path is expected; `5` and `"5"` are one value to some tools, so a type that the list has no value of is not decided either), a string longer than 4096 bytes, a path that cannot be read with certainty (below), an array index that is no index, more than 4096 selected values, and a decision that costs more than a fixed budget (16 MiB of text looked at, a few tens of milliseconds). Arguments that do not parse lock too. A mistake in the rule can therefore only lock too much, never too little. Configuration errors put the server out of service (`config_error`, the message names the problem and the rule, never a value): an unknown or repeated field, a missing `tools`/`when`/`arg`, an empty list, two comparisons in one condition, a number with a fraction or exponent, a pointer that is not one, a root that is not an absolute path, a limit exceeded, or `"rules": []`. A rule whose `tools` are all locked for every call by `tools` anyway is reported as a warning ("has no effect").
- **Paths (`under`, `notUnder`).** The argument is put in one form before it is compared: it must be absolute (start with `/`); `.`, `..` and repeated slashes are resolved lexically (`/files/../etc` is `/etc`, `..` does not climb above `/`); a trailing slash is ignored. A path that is **not** read with certainty is not decided and therefore locks: a relative path, `~`, a URL (`file://...`), a drive letter, a backslash, a control character or NUL, a `%`-escape (`%2e%2e`, `%2f`: a tool that decodes its input reads another path than the one compared), a path over 4096 bytes. The roots of the configuration must be absolute, without `..`, backslashes, control characters and `%`-escapes. A path equals a root or lies below it (`/files` holds `/files` and `/files/a`, not `/filesystem`); the root `/` holds every path.
- **Not covered, by design.** A rule reads the *words* of a call; it does not know what the tool does with them. Symbolic links, a file system that ignores case, Unicode normalisation of file names, a tool that expands `$VAR` or `*`, a path that a second argument modifies, and a second spelling of the same argument (an alias that the tool also reads, which a schema with `additionalProperties: false` refuses earlier) are not seen; paths are read as POSIX paths: `/files/link` may point to `/etc`, `/FILES/x` may be `/files/x`. Write rules as allow lists (`notUnder`, `notIn`: whatever is not named is locked), which fail in the safe direction, and let the tool or its container bound what a path may reach. `glob` compares the text as written, with none of this canonicalisation: it suits fixed names, not paths. A time window (7) covers every call of the tool, also those that a rule would lock: it is the operator's decision about the tool for that time.
- **Where it acts.** In the gate (5.3), after the schema check, the secret scan of the arguments and the call limit, and before the wake: a call that the rule locks and that is refused for a missing approval gives the call back to the limit and starts nothing. A call that fails the filter, the schema check, the scan or the limit never reaches the rules, so it never becomes an unlock request. Without a known tool list the rules still decide (they need only the tool name and the arguments). `request_unlock` accepts a tool that a rule is about (the window then covers every call of it, 7), and refuses one that nothing locks. The error is `locked`, with the text "it is locked because of its arguments"; it names no argument value. `list_tools` and `get_tool_schema` give `lockedWhen`, the conditions in words, for a tool that is locked only for some arguments (`locked` stays `false` for it; it is `true` only if the tool is locked for every call), `list_servers` the tool patterns as `argumentLockedTools`. Both are cut down to tools the calling bot may see, like `lockedTools`. The log names server, tool and rule number, never a value; the unlock request holds the arguments like any single-call request (7.2).
- **Reload.** A change of `unlock.rules` takes effect with the next call, without a restart.
- **Tests.** The rule language (every comparison and its negation, lists, wildcards, missing, `null`, wrong types, numbers, escapes in pointers); paths (traversal, doubled slashes, relative, encoded, backslash, NUL, long, sibling directories, the root) with a fuzz test of the promise "if `notUnder /files` lets a call pass, it resolves below `/files`"; the cost (a backtracking glob, a million-element selection, hostile strings against the budget); the configuration (every mistake, no value in an error, defaults, warnings, reload); through the hub: the call that is locked and the one that runs, binding of the approval to the arguments, time windows, hidden tools, listings, the order with the call limit and the secret scan, the gate before the wake.

---

## 13. v1 scope versus v2

**v1:** everything in 2–12, plus the per-bot server lists (12.3), probes and metrics (12.4) signed events (12.5), startup provisioning (12.6), fixed packages (12.7) and the memory and CPU per server (12.8), and in v1.1 the call limit (12.9), tool pinning (12.10), secret detection (12.11) and rules on the arguments of a call (12.12).
**Possible later additions:** `unlock.via` per server (approk/password/both); OAuth server for clients without a fixed header; upstream OAuth; per-server endpoints and `--stdio` mode; `type: sse`; elicitation/subscriptions; container chains with pre-stop hook.
