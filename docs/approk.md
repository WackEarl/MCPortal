# Unlock approvals through approk

MCPortal can ask [approk](https://github.com/WackEarl/approk) for the approval of unlock requests. MCPortal is an ordinary API client of approk; approk needs no changes, only an action, an API client and optionally a callback URL. Without approk, requests are decided on the password page `/unlock` or with `mcportal unlock grant|deny`.

## What approk sees

approk receives the parameters `server`, `minutes` (0 = only this one call), `tool`, `code` and `bot`, plus the optional parameter `request` with the first 8 characters of the request ID (display only: MCPortal does not compare it when it reads the run back). `tool` is the one tool the approval covers: for a request for minutes the unlock is a time window for that tool and no other.

**Several tools.** A request for minutes can name several tools of the server (`tools` of `request_unlock`, up to the server's `unlock.maxTools`, at most 8). approk then gets their names in the parameter `tools`, separated by a comma and a space, and `tool` stays empty. The list is always complete: the parameter takes 8 names of 128 characters, and MCPortal shortens nothing. One approval covers all tools of the list, a denial all of them too. MCPortal reads `tools` back and compares it with its own record like the other parameters.

The action needs the parameter `tools` for that. If it is missing (an action written before it existed), approk answers with an unknown parameter and MCPortal creates **no run**: it does not ask again without the list, because the approver would not see what the approval covers. The bot is told so, MCPortal logs one warning, and the operator can decide on the password page or with `mcportal unlock`, or the bot asks for one tool at a time. Requests for one tool and single calls are not affected. Once the action has the parameter, no restart of MCPortal is needed: the next request for several tools, made after the open one has ended, is sent to approk.

**Reason of the bot.** If the bot gave a `reason` with `request_unlock` (one line, at most 200 characters), the run's reason is that text in double quotes, `"<text>"`, and nothing else. Without one the run has no reason. The text comes from a model: invisible and direction-changing characters are written out as `\uXXXX` (which ones: SPEC 7.1), backslash and double quote are masked (`\\`, `\"`) so that the text cannot end the quotation and pass off what follows as part of the message. It is display only, like the arguments; a grant never depends on it. approk's reason limit (2000 characters) is far above the 200 characters of the reason plus the fixed text. A request that is already open keeps the reason it was made with.

**Action without `request`.** An action written before the parameter `request` existed answers with an unknown parameter. MCPortal then asks once more without it and puts what the approver needs into the reason, as earlier versions did: `MCPortal unlock request <first 8 characters of the request ID>`, for a single call `: one call of <tool> on <server>`, and the reason of the bot as `; reason, written by the bot: "<text>"`. MCPortal remembers that until it is restarted, so only the first request after a start is asked twice, and it logs one warning. If you add the parameter while MCPortal runs, restart MCPortal afterwards.

For a **single call** the approver also sees what will run, so that the approval shows exactly the call:

- `minutes` is 0 and `tool` names the tool.
- The optional parameter `arguments` carries the arguments of the call: the same canonical JSON that MCPortal hashes, forwards and shows on its password page (sorted keys, no insignificant whitespace), with invisible and direction-changing characters written out as `\uXXXX` exactly as the password page does (which ones: SPEC 7.1). A time window has no arguments, and the parameter stays empty.
- **Too large to show:** the parameter holds at most 8192 characters (approk counts `max_len` in characters, not bytes; checked in approk 1.0.5 and 1.1.0). If the arguments are larger (more than 8 KiB, or more once invisible characters are written out), nothing is cut and nothing is sent, and **no run is created**: an approver who cannot read the call must not be asked to approve it, because the grant covers exactly these arguments. The bot is told that the approval service was not asked and that the operator can decide on the password page or with `mcportal unlock`. The password page and `mcportal unlock` show the arguments up to 8 KiB and offer no single call for larger ones (a time window for the tool is possible). A run of such a request that already exists (from an earlier version) and is approved grants nothing: the request ends as expired with the audit detail "approval refused: the arguments of the call were not shown in full".
- **Display only.** The grant stays bound to bot, server, tool and the SHA-256 hash of the arguments in MCPortal's own record; MCPortal does not read the `arguments` parameter back and never grants anything because of it.
- **Secrets.** The arguments are the bytes the password page already shows the operator, nothing more, but a call that carries a secret (a password or token in an argument) now also leaves that value in approk, which keeps the parameters with the run record, on its approval and run pages and for the people and API clients that may read them. Lock only tools whose arguments the operators of approk may see, or leave `arguments` out of the action: MCPortal then puts the arguments into the reason instead (see below), so the exposure is the same. To keep arguments away from approk completely, decide such requests on the password page or with the CLI.

An action without the `arguments` parameter (written before it existed) answers with an unknown parameter; MCPortal then asks again with the arguments in the reason, after the reason of the bot if there is one (`"<text>"; arguments: <canonical JSON>`), remembers that until it is restarted and logs one warning. If `request` is missing too, approk names both in one answer and MCPortal asks again only once. Add the parameters to the action to have them in their own fields.

## Flow

1. A bot calls a locked tool, or calls `request_unlock`. MCPortal stores a request (random ID, 6-character code, valid 30 minutes, one open request per bot and server) and creates a run: `POST /api/v1/actions/mcportal-unlock/runs` with `{"params": {...}, "reason": "...", "approval_ttl": "30m0s"}`: `approval_ttl` is the time the request has left, so the approval in approk ends when the request does and approk shows that deadline instead of its own default (approk's `approvals.ttl` has to be at least 30 minutes, its default is 24 hours). It stores the `run_id` (unique) and hands `approval_url` and the code to the bot.
2. The bot tells the operator the code; the operator compares it with the code shown in approk and approves (approk requires its own login and TOTP).
3. approk runs the action. Its only part calls MCPortal's `/livez` (harmless, read-only); the run ends as `succeeded`.
4. MCPortal learns about it in one of two ways, both ending in the same check:
   - **Callback** (optional): approk posts to `/approk/callback`. MCPortal checks the signature (`X-Approk-Signature: t=<unix>,v1=<hex HMAC-SHA256(secret, t + "." + body)>`, compared in constant time; `t` at most 5 minutes old and at most 1 minute in the future; body at most 64 KiB; POST only; any failure is `401` without a reason), drops known delivery IDs (`delivery_id` from the signed body; the `X-Approk-Delivery` header must agree; IDs are kept 24 hours) and ignores runs that do not belong to one of its pending requests (a run that approk reports before MCPortal has recorded it, which can happen within the first moments after a request, is remembered for a minute, at most 128 of them, and read back as soon as it is recorded). **A callback grants nothing itself**: it only triggers the read-back below. If the read-back fails, the answer is `503`, so approk retries.
   - **Polling**: every 5 seconds MCPortal reads back the runs of its pending requests. Unlocks work without a callback URL.
5. **Read-back** with MCPortal's own token: `GET /api/v1/runs/{id}`. MCPortal grants only if `run.action_id` is the unlock action, `run.kind` is `fixed`, `run.state` is `succeeded`, the run carries an `approval` that a person gave (`approval.state` is `approved` and `approval.decided_by` starts with `user:`), `run.params` equal its own record (server, minutes, tool, tools, code, bot; `arguments` and `request` are display only and not compared) and `run.created_at` is not older than the request (1 minute tolerance for clock differences). `denied` ends the request with a 2-minute cooldown for the bot and server; `expired`, `stale`, `cancelled`, failed and other final states end it without a grant, and so does a `succeeded` run without an approval by a person (see below); waiting and running states change nothing.
6. The state change `pending → granted` is atomic, so a run grants at most once, whichever of callback and poll comes first. The duration and the binding come from MCPortal's own request, never from approk; the duration is capped to the server's current `maxMinutes`.

## Setup in approk

Keep the action on `approval: required`. With `approval: none` approk runs every request by itself, so a run succeeds although nobody decided; MCPortal never unlocks on such a run and ends the request, and it logs a warning at start if the action does not require an approval.

The action (one file in approk's actions directory):

```yaml
id: mcportal-unlock
title: "MCPortal: unlock server"
description: "Unlocks a locked MCP server in MCPortal for a bot. Compare the code with the one the bot names."
approval: required
rate_limit: {max: 20, per: 1h}
params:
  - {name: server,  type: string, pattern: '^[a-z0-9][a-z0-9_-]{0,63}$', required: true}
  - {name: minutes, type: int, min: 0, max: 240, required: true, description: "0 = only this one call"}
  - {name: tool,    type: string, pattern: '^[A-Za-z0-9_.*-]{0,128}$', default: ""}
  - {name: tools,   type: string, pattern: '^([A-Za-z0-9_.-]{1,128}(, [A-Za-z0-9_.-]{1,128}){0,7})?$', default: "", description: "Names of all tools of a request for more than one; tool is empty then"}
  - {name: code,    type: string, pattern: '^[A-HJ-NP-Z2-9]{6}$', required: true}
  - {name: bot,     type: string, pattern: '^[a-z0-9][a-z0-9_-]{0,63}$', required: true}
  - {name: arguments, type: string, max_len: 8192, default: "", description: "Arguments of a single call, shown to the approver; display only"}
  - {name: request, type: string, pattern: '^[A-Za-z0-9-]{0,64}$', default: "", description: "First characters of the request ID in MCPortal; display only"}
display:
  title: "Unlock ${server}"
  requested_by: bot
  highlight:
    - {param: tool,    label: "Tool"}
    - {param: tools,   label: "Tools"}
    - {param: minutes, label: "Access", values: {"0": "one call"}, suffix: " min"}
    - {param: code,    label: "Code"}
  details: [request]
parts:
  - id: confirm
    title: "Confirm unlock"
    purpose: "Harmless read-only call to MCPortal; MCPortal grants access itself after checking the run"
    category: safe
    executor: mcportal
    language: http
    code: "call health"
```

The block `display` puts what matters at the top of approk's pages: the title "Unlock SERVER", the bot that asks, the tool or tools, the access and the code. The server and the bot are then also in approk's push notifications. **It needs approk 1.3.0 or newer; an older approk refuses the whole file**, so update approk first. With an older approk leave the block out (from `display:` to `details: [request]`); everything else, also the parameter `request`, works with it. Changing the action makes open approvals of the old version end as `stale`, so change it while no unlock request is open, and check it with `approk validate`.

The `http` executor it uses (approk's server configuration):

```yaml
executors:
  mcportal:
    type: http
    base_url: "https://mcportal.example.com"
    requests:
      health:
        method: GET
        path: /livez
        read_only: true
        expect: { status: [200] }
```

The API client, allowed to request only this action and to cancel its own runs (clients read only their own runs):

```sh
approk client add mcportal --actions mcportal-unlock --cancel   # prints the token once
approk client callback mcportal https://mcportal.example.com/approk/callback   # optional; prints the signing secret once
```

The `--cancel` right lets MCPortal cancel the run when it ends a request itself: the request expires after 30 minutes, the operator decides on MCPortal's password page or with the CLI, or the bot's token is revoked. Without it, the run stays open in approk until approk's own approval expiry, and an approval given then shows `succeeded` in approk although MCPortal unlocked nothing. MCPortal works without the right: it logs one warning and stops trying. A `401` from approk is not a missing right but a rejected token (wrong, revoked or expired): MCPortal logs that separately and keeps retrying. Failed cancels are retried for an hour. Runs that approk decided itself (approved, denied, expired) are never cancelled.

`server` is a pattern, not a list: new locked servers need no change in approk. Locked servers whose names do not match the pattern (for example with upper-case letters or dots) cannot be unlocked through approk; MCPortal logs a warning at start, and the CLI still works.

## Settings in MCPortal

| Variable | Meaning |
|---|---|
| `MCPORTAL_APPROK_URL` | approk's address, e.g. `https://approk.example.com`. Not set: approk binding off. |
| `MCPORTAL_APPROK_TOKEN` | The token of the `mcportal` client (or `MCPORTAL_APPROK_TOKEN_FILE`). |
| `MCPORTAL_APPROK_CALLBACK_SECRET` | The callback signing secret (or `_FILE`). Not set: no `/approk/callback` endpoint, polling only. |
| `MCPORTAL_APPROK_ACTION` | The action ID, default `mcportal-unlock`. |

## When approk is unavailable

The request fails closed: the bot gets the code and the hint that the approval service could not be asked, and the call stays locked. The operator can still decide on the password page or with `mcportal unlock grant <request-id>` (a single call: read it with `mcportal unlock show <request-id>` and repeat the command with `--yes`). MCPortal submits the open request to approk again every 5 seconds (and on the bot's next locked call or `request_unlock`) until it has a run or expires.

## Contract test

`internal/approk/contract_test.go` runs the binding against a real approk binary: it writes the action and the http executor above, creates the API client and the callback with approk's CLI, requests runs through MCPortal's unlock service, approves and denies them as a signed-in approver through approk's API, and checks the signed callback, the read-back of `GET /api/v1/runs/{id}` (including `run.params`), polling without a callback, a single-call unlock, a time window for two tools with one approval and the denial cooldown, once with the action above and once with one from before `request` and `display`. It runs when `MCPORTAL_APPROK_BIN` names the binary; CI downloads a pinned approk release and verifies its SHA-256 first.

The binary has to be approk 1.3.0 or newer, because the action has the block `display`.

```sh
MCPORTAL_APPROK_BIN=/path/to/approk go test -race -count=1 -run TestContractWithRealApprok -v ./internal/approk
```

## Run both with Docker Compose

A complete setup of MCPortal and approk side by side is in [`examples/approk/`](../examples/approk):

| File | Content |
|---|---|
| [`docker-compose.yml`](../examples/approk/docker-compose.yml) | Both services on one network, their volumes, the secrets as files and the published ports |
| [`mcp.json`](../examples/approk/mcp.json) | MCPortal's servers: `everything` (open) and `files` (locked until approved) |
| [`approk.yaml`](../examples/approk/approk.yaml) | approk's server configuration with the `http` executor `mcportal` that calls `http://mcportal:8080/livez` |
| [`actions/mcportal-unlock.yaml`](../examples/approk/actions/mcportal-unlock.yaml) | The unlock action from [Setup in approk](#setup-in-approk) |

### 1. Prepare the files

```sh
git clone https://github.com/WackEarl/MCPortal.git
cd MCPortal/examples/approk
mkdir secrets
(umask 077
 openssl rand -hex 32 > secrets/mcportal_secret_key
 openssl rand -hex 32 > secrets/approk_secret_key
 printf '%s' 'choose a long admin password' > secrets/approk_bootstrap_password)
: > secrets/approk_client_token     # filled in step 2, must exist before MCPortal starts

# approk runs as the user 65532 and has to be able to read its files.
sudo chown 65532:65532 secrets/approk_secret_key secrets/approk_bootstrap_password approk.yaml
sudo chown -R 65532:65532 actions
sudo chmod 400 secrets/approk_secret_key secrets/approk_bootstrap_password
# MCPortal reads its files as root, but without DAC_OVERRIDE: root can only
# read files it owns or that others may read.
sudo chown root:root secrets/mcportal_secret_key secrets/approk_client_token mcp.json
sudo chmod 400 secrets/mcportal_secret_key secrets/approk_client_token
sudo chmod 600 mcp.json

export MCPORTAL_VERSION=<VERSION>   # an image tag, the release version without the leading v (1.0.3); releases: https://github.com/WackEarl/MCPortal/releases
export APPROK_VERSION=<VERSION>     # an image tag, the release version without the leading v (1.3.0 or newer, see Setup in approk); releases: https://github.com/WackEarl/approk/releases
```

Permissions: the secret files have mode `0400`, so no other user of the host and none of the stdio servers can read them. Without `sudo`, make the directories searchable and the files readable by everyone instead (`chmod 755 . secrets actions && chmod 644 secrets/* approk.yaml actions/* mcp.json`). That works, but every user of the host can read the secrets, so only do it on a machine that you alone use; MCPortal also warns about a config file or secret file that every user can read. The named volumes get their owner from the images.

### 2. Start approk and create its API client

MCPortal needs the token of approk's API client `mcportal` before it starts, and approk prints that token only when the client is created. So start approk first:

```sh
docker compose up -d approk
docker compose exec approk approk validate
docker compose exec approk approk client add mcportal --actions mcportal-unlock --cancel \
  | sudo tee secrets/approk_client_token >/dev/null
sudo chown root:root secrets/approk_client_token && sudo chmod 400 secrets/approk_client_token
```

`--cancel` lets MCPortal cancel the run when it ends a request itself (see [Setup in approk](#setup-in-approk)). `tee` keeps the token out of the terminal and the shell history.

### 3. Start MCPortal and create a bot

```sh
docker compose up -d
docker compose exec mcportal mcportal token create alpha   # prints the bot's token once
docker compose exec mcportal mcportal passwd               # password for the password page /unlock
docker compose exec mcportal mcportal doctor
docker compose logs mcportal | grep approk                 # "approk binding on"
```

### 4. The flow

Both web UIs are published on `127.0.0.1` only: MCPortal on <http://localhost:8080> (bots use `/hub`, the operator `/unlock`) and approk on <http://localhost:8081>. Between the containers, MCPortal reaches approk as `http://approk:8080` and approk reaches MCPortal as `http://mcportal:8080`. For real use, put a reverse proxy with HTTPS in front of both and set `MCPORTAL_PUBLIC_URL` and approk's `server.base_url` to the public addresses.

1. The bot `alpha` calls a tool of the locked server `files`, for example `call_tool` with `{"server": "files", "tool": "list_directory", "arguments": {"path": "/files"}}`, or asks for a time window with `request_unlock`.
2. MCPortal answers with `locked`, a 6-character `code`, the `requestId` and an `approvalUrl` in approk, and creates a run of `mcportal-unlock` in approk with the server, the minutes, the tool, the code, the bot and the start of the request ID and, for a single call, the arguments of the call (display only).
3. The bot tells the operator the code. The operator opens the `approvalUrl` (or the list of open approvals in approk), signs in as `admin` with the password from `secrets/approk_bootstrap_password`, compares the code and approves.
4. approk runs the action, whose only part is the harmless `GET /livez` on MCPortal. MCPortal reads the run back from approk (every 5 seconds, or at once when a callback arrives), checks that it belongs to its own request and grants the unlock (`unlock granted via=approk trigger=callback|polling kind=window|once tool=…` in the log, which also says whether a callback or the polling brought the approval, `granted_via_approk` in `mcportal audit --bot alpha`).
5. The bot repeats the same call and it goes through.

The password page `/unlock` and `docker compose exec mcportal mcportal unlock grant <request-id> --yes` keep working as well.

### Optional: signed callbacks

Without a callback URL, MCPortal learns about a decision by polling approk every 5 seconds. To be told at once, set the callback URL of the client and keep the signing secret that approk prints once:

```sh
docker compose exec approk approk client callback mcportal http://mcportal:8080/approk/callback \
  | sudo tee secrets/approk_callback_secret >/dev/null
sudo chown root:root secrets/approk_callback_secret && sudo chmod 400 secrets/approk_callback_secret
```

Then uncomment the three `approk_callback_secret` lines and the line `MCPORTAL_APPROK_CALLBACK_SECRET_FILE` in `docker-compose.yml` and restart MCPortal with `docker compose up -d mcportal`. The log then shows `approk callbacks enabled`. Polling stays on as a fallback. Callbacks need `APPROK_SECRET_KEY`, which the example sets.

### Accounts from files

Both projects can create accounts at start from files: MCPortal the operator password (`MCPORTAL_OPERATOR_PASSWORD_FILE`) and bot tokens (`provision.bots.<bot>.tokenFile`), approk more users and API clients (the `provision` block). An approk client token can be generated beforehand (`apk_` + 8 + `_` + 48 lowercase hex characters) and handed to both sides as the same file, so no command has to run in a container. They need MCPortal v1.0.0-rc6 and approk v1.0.0-rc9 or newer; the example as a whole needs approk 1.3.0 because of the block `display`, and CI runs the contract test of MCPortal's approk binding against approk v1.3.0-rc1. The callback URL and its signing secret are set with `approk client callback` in any case.
