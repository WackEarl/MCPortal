<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/logo-dark.svg">
    <img src="assets/logo.svg" alt="MCPortal logo" width="440">
  </picture>
</p>

<h3 align="center">One endpoint for all your MCP servers. A human unlocks the sensitive ones.</h3>

<p align="center">
  A self-hosted MCP gateway for bots: stdio and HTTP servers behind a single endpoint, started on demand,<br>
  with per-bot tokens, tool filters and <b>human-approved unlocks</b> for locked servers.<br>
  Written in Go, shipped as a static binary and a multi-arch container image.
</p>

<p align="center">
  <a href="#quick-start">Quick start</a> ·
  <a href="#configuration">Configuration</a> ·
  <a href="#documentation">Docs</a> ·
  <a href="#security-model">Security</a>
</p>

<p align="center">
  <a href="https://github.com/WackEarl/MCPortal/actions/workflows/ci.yml"><img src="https://github.com/WackEarl/MCPortal/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI status"></a>
  <a href="https://github.com/WackEarl/MCPortal/releases"><img src="https://img.shields.io/github/v/release/WackEarl/MCPortal?include_prereleases" alt="Latest release"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/WackEarl/MCPortal" alt="License: MIT"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/WackEarl/MCPortal" alt="Go version"></a>
  <img src="https://img.shields.io/badge/platforms-linux%2Famd64%20%7C%20linux%2Farm64-informational" alt="Platforms: linux/amd64 and linux/arm64">
  <img src="https://img.shields.io/badge/MCP-Streamable%20HTTP-6f42c1" alt="MCP over Streamable HTTP">
  <a href="https://github.com/WackEarl/MCPortal/actions/workflows/ci.yml"><img src="https://raw.githubusercontent.com/WackEarl/MCPortal/badges/coverage.svg" alt="Test coverage"></a>
  <a href="https://scorecard.dev/viewer/?uri=github.com/WackEarl/MCPortal"><img src="https://api.scorecard.dev/projects/github.com/WackEarl/MCPortal/badge" alt="OpenSSF Scorecard"></a>
  <a href="https://github.com/WackEarl/MCPortal/pkgs/container/mcportal"><img src="https://img.shields.io/badge/ghcr.io-wackearl%2Fmcportal-2496ED?logo=docker&logoColor=white" alt="Container image on ghcr.io"></a>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/demo-dark.gif">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/demo.gif">
    <img src="docs/assets/demo.gif" alt="Animated demo: a bot calls a tool of the open server notes, which wakes; its call of send_mail on the locked server mail is refused with an unlock request and a code; the request appears on the Unlock page, the operator compares the code and approves it; the bot repeats the same call, the mail is sent and the Servers page shows mail running. The panel on the left shows the bot's calls and answers." width="900">
  </picture>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/unlock-overview-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/unlock-overview.png">
    <img src="docs/assets/unlock-overview.png" alt="MCPortal unlock page: open unlock requests with their code, bot, tool and time left and a Decide button each; below them the active unlocks with a Lock now button, a collapsed section to unlock in advance and the five most recent audit entries; the theme switch is in the header" width="900">
  </picture>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/servers-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/servers.png">
    <img src="docs/assets/servers.png" alt="MCPortal servers page: a table with one row per configured server showing its kind, status, uptime, memory, CPU use, number of tools and last error; the header links to the Servers and Unlock pages" width="900">
  </picture>
</p>

> **Status:** stable. Releases follow [semantic versioning](https://semver.org); see the [changelog](CHANGELOG.md) for what changed. The design is in [docs/SPEC.md](docs/SPEC.md).

## 💡 Why MCPortal?

Every MCP server you hand to a bot is a capability. Some are harmless, others
can send mail, write files or open doors. MCPortal sits in between: bots talk to
**one** endpoint with **their own token**, and servers you mark as *locked* stay
closed until a person unlocks them, for a time window or for a single call.

- **One endpoint** (`/hub`) with a few meta-tools instead of dozens of connectors per bot: `list_servers`, `list_tools`, `get_tool_schema`, `call_tool`, `wake_server`, `sleep_server`, `request_unlock` and `lock_server`.
- **On-demand servers:** stdio servers start on the first call and sleep when idle; HTTP servers can have their containers started and stopped as well.
- **Locked servers** with grants bound to the bot, the server and, for a single call, the tool and its exact arguments.
- **Third-party code stays contained:** stdio servers run under an unprivileged UID and cannot read MCPortal's database, keys or environment. They share that one UID, one `HOME` and the caches with each other, so they are not isolated from each other; give servers of different trust or with secrets of their own `"type": "docker"` (a sandbox container each). See [Users and permissions](docs/deployment.md#users-and-permissions).
- **Works with [approk](https://github.com/WackEarl/approk)**, an action service with human approval, which can decide the unlocks. MCPortal works just as well on its own, with its password page and command line.

## 🔁 How an unlock works

```mermaid
flowchart TD
    B["Bot calls a locked tool"] --> M["MCPortal refuses and creates a request with a code"]
    M --> H{"Operator compares the code"}
    H -- "approve" --> G["Grant: time window or single call"]
    H -- "deny" --> D["Denied, cooldown"]
    G --> C["Call goes through and is audited"]
```

1. A bot calls a tool of a locked server. MCPortal answers with an unlock request: a short code, and (with `MCPORTAL_PUBLIC_URL` set) a link to it.
2. The bot tells the operator the code. The operator signs in on the password page `/unlock` (or approves in approk, or on the command line), compares the code and decides.
3. A grant is created for exactly that bot, server and tool, for the chosen minutes or for one call with those arguments. The audit log records who decided and how.

<a id="quick-start"></a>

## 🚀 Quick start

### Container

Container images for `linux/amd64` and `linux/arm64` are published to the GitHub Container Registry for every version tag. Final releases get the tags `1.2.3`, `1.2`, `1` and `latest`; pre-releases only their own tag, so pick the tag you want from the [releases](https://github.com/WackEarl/MCPortal/releases):

```sh
docker pull ghcr.io/wackearl/mcportal:<VERSION>   # a tag from the releases page
```

Images, binaries and checksums are signed (keyless, with Sigstore) and come with an SBOM and a build provenance attestation; [docs/releasing.md](docs/releasing.md) shows how to verify them.

The image brings Node.js, uv with CPython 3.12 and 3.13, and git for the stdio servers. A ready-to-use setup is in [`examples/`](examples):

```sh
mkdir mcportal && cd mcportal
curl -fsSLO https://raw.githubusercontent.com/WackEarl/MCPortal/main/examples/compose.yaml
curl -fsSLO https://raw.githubusercontent.com/WackEarl/MCPortal/main/examples/mcp.json
openssl rand -hex 32 > secret_key
export MCPORTAL_VERSION=<VERSION>   # a tag from the releases page
docker compose up -d
```

Then create a token for each bot and the operator password:

```sh
docker compose exec mcportal mcportal token create my-bot   # prints the token once
docker compose exec mcportal mcportal passwd                # password for /unlock
docker compose exec mcportal mcportal doctor                # checks the setup
```

Permissions, Docker socket proxy, reverse proxy and hardening: [docs/deployment.md](docs/deployment.md).

### From source

You need the Go version from `go.mod`.

```sh
git clone https://github.com/WackEarl/MCPortal.git
cd MCPortal
go build -o mcportal ./cmd/mcportal
./mcportal validate --config examples/mcp.json
MCPORTAL_CONFIG=examples/mcp.json MCPORTAL_DATA=./data ./mcportal serve
```

Without the container, the stdio servers run as the same user as MCPortal; the separation of the servers (`MCPORTAL_CHILD_UID`) needs root and is meant for the image. Even then, MCPortal's own environment (`/proc/<pid>/environ`) is closed to them. `serve` logs a warning at start when `MCPORTAL_CHILD_UID/GID` are missing, and `mcportal doctor` reports it.

### Upgrade and backup

Everything MCPortal keeps lives in the data directory (`MCPORTAL_DATA`, `/data` in the image): the SQLite database with the bot tokens (hashed), grants, the audit log and the operator password. The configuration is your `mcp.json` and `MCPORTAL_SECRET_KEY`; keep both with the backup, because the TOTP secret can only be decrypted with that key.

1. Stop MCPortal and copy the whole data directory (the database also has `-wal` and `-shm` files next to it), or snapshot the volume.
2. Pull the new image tag (see the [changelog](CHANGELOG.md)) and start it. The database is migrated on the first start.
3. Check with `mcportal doctor` and `mcportal validate`.

The migration only goes forward: a database written by a **newer** MCPortal is refused at start (`database schema is newer than this MCPortal`) instead of being opened, so that an older version cannot damage it. To go back to an older version, restore the backup you made before the upgrade. More in [docs/deployment.md](docs/deployment.md#upgrade-and-backup).

### Connect a bot

Every bot needs its own token; `/hub` refuses all requests until one exists. Bots send it as `Authorization: Bearer <token>` to `https://<your host>/hub` (MCP over Streamable HTTP):

```sh
mcportal token create my-bot   # prints the token once; only its SHA-256 is stored
mcportal token list            # bots, token prefixes, last use
mcportal token rotate my-bot   # new token, the old one stops working
mcportal token revoke my-bot
mcportal token rename my-bot new-name   # same token, new name (docs/deployment.md)
mcportal audit --bot my-bot
```

To hand tokens over as files instead (container secrets, no command in the container), see [Provisioning from files](#provisioning-from-files).

<a id="configuration"></a>

## ⚙️ Configuration

Servers are listed in a Claude-style `mcp.json` (hot reload, `${VAR}` substitution). **You do not have to write it first:** when `MCPORTAL_CONFIG` (`/config/mcp.json` in the image) does not exist or is empty, `serve` writes [`examples/mcp.json`](examples/mcp.json) there (mode 0600, logged); a file with content is never touched. Mount a directory or a volume at `/config` for that, see [Default mcp.json](docs/deployment.md#default-mcpjson). The example has two open servers, one with a few locked tools and one locked as a whole, all without secrets and at exact versions:

```json
{
  "mcpServers": {
    "everything": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-everything@2.4.1"],
      "description": "Reference server with demo tools to try MCPortal; open to every bot. Remove it when you are done.",
      "idleMinutes": 15
    },
    "time": {
      "command": "uvx",
      "args": ["mcp-server-time==2026.12.5"],
      "description": "Current time and time zone conversion; open to every bot",
      "idleMinutes": 15
    },
    "memory": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-memory@2.2.3"],
      "env": {"MEMORY_FILE_PATH": "/cache/memory.jsonl"},
      "description": "Knowledge graph shared by all bots, kept in the /cache volume; reading and adding are open, deleting needs an unlock",
      "unlock": {"tools": ["delete_*"], "maxMinutes": 30}
    },
    "fetch": {
      "command": "uvx",
      "args": ["mcp-server-fetch==2026.12.11"],
      "description": "Reads web pages as text. It can reach every address MCPortal can, so the whole server is locked until an operator approves",
      "unlock": {"maxMinutes": 15}
    }
  }
}
```

A server can start from a **fixed package** instead of `npx` or `uvx`: MCPortal installs it once at the exact version, from a lock file, and starts the executable directly (no download at a start, no wrapper process, no drift of the dependencies):

```json
{
  "mcpServers": {
    "everything": {"package": "npm:@modelcontextprotocol/server-everything@2.4.1"},
    "fetch": {"package": "pypi:mcp-server-fetch==2025.4.7", "python": "3.13"}
  }
}
```

`bin` picks the executable of a package that has several. `mcportal packages install` installs ahead of time, `mcportal update` shows newer versions, and the install directory and the lock file are described in [Fixed packages](docs/deployment.md#fixed-packages).

To lock by what a tool *does* instead of by its name, set `"unlock": {"lockUnlessReadOnly": true}` (off by default): every tool that the server does not report with `readOnlyHint: true` is locked, so a new writing tool is closed from the day it appears. It adds to `tools` (`{"tools": ["delete_*"], "lockUnlessReadOnly": true}` locks both). The hint is the server's own claim and is only ever used to lock more, never to open a tool that `tools` names; tools that are not known yet are locked. For a server that you do not trust to describe its tools, list them in `tools` instead (see [docs/SPEC.md](docs/SPEC.md#74-lock-by-annotation-lockunlessreadonly)).

To keep a bot away from some servers, add a `bots` object: `"bots": {"researcher": {"servers": ["everything"]}}`. A bot with an entry sees and reaches only the listed servers (the others look like they do not exist); bots without an entry are not restricted. The lists reload with the file. To narrow the tools of a listed server for one bot, add `tools`: `"researcher": {"servers": ["mail"], "tools": {"mail": {"allowTools": ["list_*", "read_*"]}}}` (`allowTools` and/or `denyTools`, the same patterns as for a server). The bot sees and calls only the tools that the server and its own filter both allow; a hidden tool looks like a tool that does not exist. A mistake in the entry (also a server in `tools` that is not in `servers`) closes all servers of that bot.

Roles give many bots the same rights: `"defaultRole": "default", "roles": {"default": {"servers": {"allow": ["fetch", "vikunja-${bot.name}"]}}, "dev": {"extends": "default", "servers": {"allow": ["mail"], "deny": ["smtp-*"]}}}, "bots": {"gary": {"role": "dev", "servers": {"deny": ["mail"]}}}`. A bot without an entry gets `defaultRole`; an entry can only narrow its role (`deny`, `tools`), `deny` always wins, and a mistake leaves a bot with fewer servers, never more. `mcportal access --bot gary` shows what a bot may use and why not (SPEC 12.3a).

To lock a tool only for risky arguments instead of for every call, give `unlock` rules: `"unlock": {"rules": [{"tools": ["write_file", "move_file"], "when": [{"arg": "/path", "notUnder": "/files"}]}]}` locks a `write_file` call only if its `path` lies outside `/files`; a call inside runs without an approval, one outside asks like any locked call (the approval is for exactly that call). A condition names a JSON pointer into the arguments (`/path`, `/files/*/path`) and one comparison: `in`/`notIn`, `glob`/`notGlob`, `under`/`notUnder` (paths are made canonical first: `..`, `//` and `.` are resolved, relative paths, `%`-escapes and backslashes are not trusted) or `exists`. Whatever cannot be decided (a missing or odd argument, a path that cannot be read with certainty, a huge value) locks the call. Rules add to `tools` and never open a tool that it locks; prefer allow lists (`notUnder`, `notIn`) and check the tool names of a rule against `list_tools`: a misspelt tool pattern locks nothing. `list_tools` shows a bot which calls are locked (`lockedWhen`). Details and limits (symlinks, case-insensitive file systems) are in [the specification](docs/SPEC.md#1212-rules-on-the-arguments-of-a-call-in-v11).

To stop a loop or a faulty bot from calling one tool again and again (a mail tool that sends a thousand mails), give the server a call limit per tool: `"rateLimit": {"send_mail": {"calls": 3, "perMinutes": 60}}`. Each bot may then call `send_mail` of that server at most 3 times in any 60 minutes; the next call is refused with `rate_limited` and says in how many seconds it may try again. The limit is per bot and per tool (exact names, no patterns), off without `rateLimit`, and applies after the tool filter and the argument check but before the unlock gate. The counters are in memory: a config reload keeps them, a restart of MCPortal resets them. A mistake in `rateLimit` (also a misspelt field name) puts that server out of service rather than leaving the tool unlimited. Details: [docs/SPEC.md](docs/SPEC.md#129-call-limit-per-tool-in-v11).

To stop a server from rewriting a tool after you have looked at it (a changed description is a prompt injection that no approval of a call catches), set `"pinTools": true` on it. Only tool definitions that you approved with `mcportal pin approve --server S --all` (or per tool, after `mcportal pin show`) reach a bot; a tool that the server changed later keeps being served as approved until you approve the new definition, and a new tool is not served until you approve it. Nothing is approved by itself, so a server with `pinTools` serves no tool until you have confirmed them. `mcportal pin list` shows what waits, the event `tool_changed` tells when something changed. An approval belongs to the server name and the tool name, not to its start command: after you change `command`, `image` or `url` of a pinned server, run `mcportal pin revoke --server S` and approve again. Off without `pinTools`. Details: [docs/SPEC.md](docs/SPEC.md#1210-tool-pinning-in-v11).

To keep tokens and keys from reaching a server in the arguments of a call, or from coming back in a result, set `"secretScan": true` on the server. MCPortal then looks for what has the form of a secret (access tokens of common services, private key blocks, JWTs, URLs with a password, `Authorization` values) and reports each finding in the log, the audit log (`secret_warned`), the event `secret_detected` and the metric `mcportal_secret_findings_total`: the kind and the position in the JSON, never the value. Warn first, because a pattern can raise a false alarm. `"secretScan": "block"` refuses a call whose arguments carry a secret (error `secret_detected`, the server is never reached, no unlock request is created) and withholds a result that carries one (the tool has already run by then); `{"arguments": "block", "results": "warn"}` sets each direction on its own. It is off by default, a mistake in the setting (or a misspelt field) puts the server out of service, and a reload applies it at once. It finds secrets with a form of their own; an encoded or split secret, or a plain password, is not found, so treat it as a safety net. See [docs/SPEC.md](docs/SPEC.md#1211-secret-detection-in-v11).

If you know which fields of an answer hold a password or a key, name them in `redactResults` on the server:

```json
"redactResults": [{"tools": ["get_config"], "fields": ["password", "api_key"]}]
```

Their values then reach neither the bot nor a file it downloads nor the log: they are replaced by `[redacted]` in JSON and in text such as YAML. An answer that cannot be redacted (for example one over 8 MiB) is withheld with the error `result_withheld`. It goes by the name of the field, so text that does not name it stays, and in doubt it takes out too much. **A bot that writes a redacted answer back overwrites the real value with `[redacted]`.** Limits and details: [SPEC](docs/SPEC.md), 12.14.

To let bots load files from the internet straight onto the server, add a server of the type `download`. MCPortal runs it itself; it has one tool, `download_file`:

```json
"download": {
  "type": "download",
  "hosts": ["downloads.example.com", "cdn*.example.net"],
  "directories": ["/downloads"],
  "maxMB": 100,
  "timeoutMinutes": 15
}
```

It loads files only over HTTPS, only from these hosts (redirects included) at public addresses, and writes only below these directories. Mount them and make them writable for the user of the servers. A `*` in a host stands for any characters inside one label: **do not use it where strangers can choose the name** (cloud storage, for example). See [Downloads from allowed hosts](docs/deployment.md#downloads-from-allowed-hosts).

`mcportal validate --config mcp.json` lists errors and warns about unpinned packages and about a config file that the stdio servers could read (keep it at mode `0600`, owned by root; `serve` and `mcportal doctor` warn about it too). It also reports a docker server without `MCPORTAL_DOCKER_SANDBOX_URL` and a server with `wake` without `MCPORTAL_DOCKER_URL` as errors, because calls to them fail with `config_error`. Its exit code is `0` when every server is usable (warnings are fine), `1` when a server has an error or the file cannot be read, and `2` for a usage error or unusable settings, so it can gate a deployment in a script. All fields (HTTP servers with `url`, `allowTools`/`denyTools`, `unlock`, `rateLimit`, `wake`, `idleMinutes`) are described in [docs/SPEC.md](docs/SPEC.md#3-config).

Settings come from environment variables; every `NAME` also accepts `NAME_FILE` for secrets:

| Variable | Meaning |
| --- | --- |
| `MCPORTAL_CONFIG` | Path of `mcp.json` (default `/config/mcp.json`) |
| `MCPORTAL_DATA` | Data directory with the SQLite database (default `/data`) |
| `MCPORTAL_LISTEN` | Listen address (default `:8080`) |
| `MCPORTAL_PUBLIC_URL` | Public address; bots get a link to their unlock request. Cookies are `Secure` unless it starts with `http://`. Use the address the operator opens: on `localhost`, `127.0.0.1` or `::1` the links only open on the MCPortal host, and `mcportal doctor` warns when it is unset or points there |
| `MCPORTAL_TRUSTED_PROXIES` | Comma-separated CIDRs of your reverse proxy, so that clients are told apart behind it |
| `MCPORTAL_SECRET_KEY` | 32 bytes (`openssl rand -hex 32`) that encrypt the TOTP secret |
| `MCPORTAL_CHILD_UID`, `MCPORTAL_CHILD_GID` | User and group the stdio servers run as (set together; `10001` in the image). They separate third-party servers from MCPortal's data, not from each other (all stdio servers share this one user), and need root with the `SETUID`, `SETGID` and `KILL` capabilities. Without them the servers run as MCPortal's own user and can read and change its data and grants: `serve` warns at start and `mcportal doctor` reports it |
| `MCPORTAL_PACKAGES`, `MCPORTAL_PACKAGES_LOCK` | Directory of the installed [fixed packages](docs/deployment.md#fixed-packages) (default `/packages`) and their lock file (default `lock.json` in it) |
| `MCPORTAL_SECRETS_DIR` | Directory of the files that `${file:/secrets/name}` in `mcp.json` may read (default `/secrets`; mount it read-only). See [Secrets from files](docs/deployment.md#secrets-from-files) |
| `MCPORTAL_FILE_LINKS_MB` | Largest file in MiB (up to 90) that bots may upload and download over short-lived [file links](docs/deployment.md#file-links); needs `MCPORTAL_PUBLIC_URL`; off by default (0) |
| `MCPORTAL_BOT_RATE`, `MCPORTAL_BOT_BURST`, `MCPORTAL_BOT_CONCURRENCY` | Per-bot limits (defaults 50 requests/s, burst 200, 64 concurrent; 0 = unlimited) |
| `MCPORTAL_AUDIT_RETENTION_DAYS` | Days that audit entries and unlock requests that are over are kept (default 365, 7 to 3650; `0` = never delete). See [Retention](docs/deployment.md#retention) |
| `MCPORTAL_IDLE_MINUTES` | Default idle time before a server sleeps (default 60) |
| `MCPORTAL_DOCKER_URL` | Docker socket proxy for [container wake](docs/deployment.md#container-wake) |
| `MCPORTAL_DOCKER_SANDBOX_URL` | Separate Docker socket proxy for the [Docker sandbox](docs/deployment.md#docker-sandbox) (`type: "docker"`) |
| `MCPORTAL_METRICS_TOKEN` / `MCPORTAL_METRICS_LISTEN` | Turn on Prometheus [metrics](docs/deployment.md#metrics) at `/metrics` (Bearer token) and/or on a separate address; off by default |
| `MCPORTAL_OPERATOR_PASSWORD_FILE` | Path of a file with the operator password; set at start if none exists, see [Provisioning from files](#provisioning-from-files) |
| `MCPORTAL_APPROK_*` | [Approvals through approk](docs/approk.md) (optional) |
| `MCPORTAL_UPDATE_CHECK` | The [status page](docs/deployment.md#status-page) asks GitHub for the latest release (at most every 6 h, cached, in the background); on by default; `false`, `0`, `no` or `off` switch it off |
| `MCPORTAL_LOG_LEVEL` | `debug`, `info`, `warn` or `error` |

### Password page

The operator decides unlock requests on `/unlock` (or with `mcportal unlock`). The page is off until a password exists:

```sh
mcportal passwd        # reads the password twice from stdin (no echo on a terminal)
mcportal totp enable   # optional; needs MCPORTAL_SECRET_KEY
```

Or let MCPortal set it at start from a file, see below. It works on phones and desktops, in a light and a dark theme, and has a full, paged audit log on `/unlock/audit`. The servers page `/servers`, behind the same login, lists every configured server with its kind, status, uptime, memory, CPU use, number of tools and last error, and refreshes itself the same way. The overview refreshes itself every few seconds (not while the tab is hidden), so a new request appears without a reload; without JavaScript it works as before. The refresh does not count as activity: a tab left open still signs out after 30 minutes idle.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/unlock-request-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/unlock-request.png">
    <img src="docs/assets/unlock-request.png" alt="MCPortal request page: code, bot, server, tool, requested duration and state, the arguments the model wrote for the call, and a decision form with a choice of how long to unlock plus Unlock and Deny buttons" width="700">
  </picture>
</p>

### Provisioning from files

Instead of running `mcportal passwd` and `mcportal token create` in the container, you can hand the operator password and the bots' tokens over as files, for example as container secrets. At start MCPortal creates what is missing:

- `MCPORTAL_OPERATOR_PASSWORD_FILE=/run/secrets/operator_password` sets the operator password if none exists.
- A `provision` block in `mcp.json` creates bots with the token of a file:

  ```json
  {"mcpServers": {}, "provision": {"bots": {"alpha": {"tokenFile": "/run/secrets/alpha_token"}}}}
  ```

  A token is `mcp_` plus 43 URL-safe base64 characters: `printf 'mcp_%s' "$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n')" > alpha_token`.

It only ever creates: a password or bot that exists is left alone (log line `already set, skipping`), also when the file has another value, and a revoked bot stays revoked. To change a credential use `mcportal passwd` or `mcportal token rotate`. A file that is missing, empty or malformed stops the start before anything is created; `mcportal validate` and `mcportal doctor` check the files first. Values are never logged or printed, and a file that every user can read gives a warning (use mode `0400`). Details: [docs/deployment.md](docs/deployment.md#provisioning-from-files).

## ✨ Features

<table>
<tr>
<td width="50%" valign="top">

**🔐 Locked servers**
- Grants per tool for a time window (up to the server's `maxMinutes`) or for a single call with exact arguments
- One request and one approval for several tools of a server
- One open request per bot and server, deny cooldown
- Audit log of every request, decision and call (`mcportal audit`)
- Emergency path on the command line (`mcportal unlock`)

</td>
<td width="50%" valign="top">

**🔌 Upstreams**
- stdio and Streamable HTTP servers
- Start on demand, idle sleep, reconnects with backoff, clean process groups
- Tool filters (`allowTools`, `denyTools`) that hide filtered tools completely
- Locks that depend on the arguments (`unlock.rules`: for example only paths outside `/files` need an approval)
- Call limits per tool and bot (`rateLimit`: for example 3 `send_mail` calls per hour)
- Tool pinning (`pinTools`): only tool definitions that you approved reach a bot; a tool that a server rewrites later stays as approved until you approve it
- Redaction (`redactResults`): takes the values of fields you name, such as passwords in a configuration, out of what a tool answers
- Secret detection (`secretScan`): finds tokens and keys in the arguments of calls and in results; warns (log, audit log, event, metric) or blocks, never shows the value
- Fixed packages: servers start from `npm:` and `pypi:` packages that are installed once at an exact version from a lock file (hash-checked), without `npx` or `uvx`
- Container wake for HTTP servers behind a Docker socket proxy
- Memory and CPU per server: `list_servers`, `wake_server`, `/health` (with a bot token), `/metrics` and the servers page `/servers` show the resident memory and the CPU use of each running stdio server
- Prometheus metrics (opt-in, token or separate address) and `/livez`, `/readyz`, `/version` probes
- Docker sandbox: stdio servers in locked-down containers (digest-pinned image, no network by default)
- [Signed events](docs/deployment.md#signed-events) (server down/up, unlock granted/expired/revoked) to your own receivers, HMAC-signed, filterable by event type, bot and server (for example to wake a bot when its unlock is approved), with retries and a queue that never blocks MCPortal

</td>
</tr>
<tr>
<td valign="top">

**🤖 Bots**
- One Bearer token per bot, stored hashed, rotatable and revocable
- Per-bot rate and concurrency limits
- [File links](docs/deployment.md#file-links) (opt-in): files up to 90 MiB go to and from tools with `curl` and one-time tokens, not as base64 through the model
- [Downloads](docs/deployment.md#downloads-from-allowed-hosts) (opt-in): a built-in server loads files from the hosts you allow into the directories you allow
- Login throttle per client address, also behind a proxy

</td>
<td valign="top">

**🛡️ Containment**
- stdio servers under an unprivileged UID and GID, without access to the database, keys or environment (one UID for all of them: `docker` servers are the isolated kind)
- Secrets in `${VAR}` and `MCPORTAL_*` are never passed to the servers
- `mcportal doctor` checks the separation, permissions, runtimes and kernel hardening

</td>
</tr>
<tr>
<td valign="top">

**🖥️ Password page**
- Argon2id password, optional TOTP, sessions with CSRF protection and a strict CSP
- Mobile-first, light and dark theme, keyboard operable, WCAG AA contrast
- Self-hosted fonts, no external requests by default

</td>
<td valign="top">

**📦 Releases**
- Static binaries and a container image for amd64 and arm64
- Keyless Sigstore signatures, SBOMs and build provenance
- [Migration guide](docs/migration.md) and `mcportal parity` for moving bots from another MCP gateway

</td>
</tr>
</table>

<a id="security-model"></a>

## 🛡️ Security model

MCPortal decides whether a call reaches a server, not what the server does with it. The main controls are the per-bot tokens, the locked servers with their grants, the separation of the stdio servers from MCPortal's data and the audit log. The in-scope threats, the residual risk of the optional approk binding and how to report a problem are in [SECURITY.md](SECURITY.md); a hardened deployment is described in [docs/deployment.md](docs/deployment.md).

<a id="documentation"></a>

## 📚 Documentation

| Document | Content |
| --- | --- |
| [docs/SPEC.md](docs/SPEC.md) | Design, configuration format, meta-tools, unlock state machine |
| [docs/deployment.md](docs/deployment.md) | Container setup, users and permissions, container wake, reverse proxy |
| [docs/approk.md](docs/approk.md) | Unlock approvals through approk, with a [Docker Compose example](docs/approk.md#run-both-with-docker-compose) of both services ([`examples/approk/`](examples/approk)) |
| [docs/migration.md](docs/migration.md) | Moving bots from another MCP gateway |
| [docs/releasing.md](docs/releasing.md) | Release pipeline and how to verify signatures |
| [CHANGELOG.md](CHANGELOG.md) | What changed in each version |

## 🧑‍💻 Development

See [CONTRIBUTING.md](CONTRIBUTING.md) for the full guide (build, tests, style, pull requests) and the [Code of Conduct](CODE_OF_CONDUCT.md).

```sh
go test -race -count=1 ./...
golangci-lint run ./...
go run ./cmd/mcportal validate --config examples/mcp.json
```

## 📄 License

[MIT](LICENSE)
