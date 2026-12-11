# Unlock approvals through approk

MCPortal can ask [approk](https://github.com/WackEarl/approk) for the approval of unlock requests. MCPortal is an ordinary API client of approk; approk needs no changes, only an action, an API client and optionally a callback URL. Without approk, requests are decided on the password page `/unlock` or with `mcportal unlock grant|deny`.

## What approk sees

approk receives exactly five parameters: `server`, `minutes` (0 = only this one call), `tool`, `code` and `bot`, plus the reason `MCPortal unlock request <first 8 characters of the request ID>`. **Tool arguments never leave MCPortal**; for single-call requests MCPortal keeps only their SHA-256 hash.

## Flow

1. A bot calls a locked tool, or calls `request_unlock`. MCPortal stores a request (random ID, 6-character code, valid 10 minutes, one open request per bot and server) and creates a run: `POST /api/v1/actions/mcportal-unlock/runs` with `{"params": {...}, "reason": "..."}`. It stores the `run_id` (unique) and hands `approval_url` and the code to the bot.
2. The bot tells the operator the code; the operator compares it with the code shown in approk and approves (approk requires its own login and TOTP).
3. approk runs the action. Its only part calls MCPortal's `/livez` (harmless, read-only); the run ends as `succeeded`.
4. MCPortal learns about it in one of two ways, both ending in the same check:
   - **Callback** (optional): approk posts to `/approk/callback`. MCPortal checks the signature (`X-Approk-Signature: t=<unix>,v1=<hex HMAC-SHA256(secret, t + "." + body)>`, compared in constant time; `t` at most 5 minutes old and at most 1 minute in the future; body at most 64 KiB; POST only; any failure is `401` without a reason), drops known delivery IDs (`delivery_id` from the signed body; the `X-Approk-Delivery` header must agree; IDs are kept 24 hours) and ignores runs that do not belong to one of its pending requests. **A callback grants nothing itself**: it only triggers the read-back below. If the read-back fails, the answer is `503`, so approk retries.
   - **Polling**: every 5 seconds MCPortal reads back the runs of its pending requests. Unlocks work without a callback URL.
5. **Read-back** with MCPortal's own token: `GET /api/v1/runs/{id}`. MCPortal grants only if `run.action_id` is the unlock action, `run.kind` is `fixed`, `run.state` is `succeeded`, `run.params` equal its own record (server, minutes, tool, code, bot) and `run.created_at` is not older than the request (1 minute tolerance for clock differences). `denied` ends the request with a 2-minute cooldown for the bot and server; `expired`, `stale`, `cancelled`, failed and other final states end it without a grant; waiting and running states change nothing.
6. The state change `pending → granted` is atomic, so a run grants at most once, whichever of callback and poll comes first. The duration and the binding come from MCPortal's own request, never from approk; the duration is capped to the server's current `maxMinutes`.

## Setup in approk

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
  - {name: code,    type: string, pattern: '^[A-HJ-NP-Z2-9]{6}$', required: true}
  - {name: bot,     type: string, pattern: '^[a-z0-9][a-z0-9_-]{0,63}$', required: true}
parts:
  - id: confirm
    title: "Confirm unlock"
    purpose: "Harmless read-only call to MCPortal; MCPortal grants access itself after checking the run"
    category: safe
    executor: mcportal
    language: http
    code: "call health"
```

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

The `--cancel` right lets MCPortal cancel the run when it ends a request itself: the request expires after 10 minutes, the operator decides on MCPortal's password page or with the CLI, or the bot's token is revoked. Without it, the run stays open in approk until approk's own approval expiry, and an approval given then shows `succeeded` in approk although MCPortal unlocked nothing. MCPortal works without the right: it logs one warning and stops trying. A `401` from approk is not a missing right but a rejected token (wrong, revoked or expired): MCPortal logs that separately and keeps retrying. Failed cancels are retried for an hour. Runs that approk decided itself (approved, denied, expired) are never cancelled.

`server` is a pattern, not a list: new locked servers need no change in approk. Locked servers whose names do not match the pattern (for example with upper-case letters or dots) cannot be unlocked through approk; MCPortal logs a warning at start, and the CLI still works.

## Settings in MCPortal

| Variable | Meaning |
|---|---|
| `MCPORTAL_APPROK_URL` | approk's address, e.g. `https://approk.example.com`. Empty: approk binding off. |
| `MCPORTAL_APPROK_TOKEN` | The token of the `mcportal` client (or `MCPORTAL_APPROK_TOKEN_FILE`). |
| `MCPORTAL_APPROK_CALLBACK_SECRET` | The callback signing secret (or `_FILE`). Empty: no `/approk/callback` endpoint, polling only. |
| `MCPORTAL_APPROK_ACTION` | The action ID, default `mcportal-unlock`. |

## When approk is unavailable

The request fails closed: the bot gets the code and the hint that the approval service could not be asked, and the call stays locked. The operator can still decide on the password page or with `mcportal unlock grant <request-id>`. MCPortal submits the open request to approk again every 5 seconds (and on the bot's next locked call or `request_unlock`) until it has a run or expires.

## Contract test

`internal/approk/contract_test.go` runs the binding against a real approk binary: it writes the action and the http executor above, creates the API client and the callback with approk's CLI, requests runs through MCPortal's unlock service, approves and denies them as a signed-in approver through approk's API, and checks the signed callback, the read-back of `GET /api/v1/runs/{id}` (including `run.params`), polling without a callback, a single-call unlock and the denial cooldown. It runs when `MCPORTAL_APPROK_BIN` names the binary; CI downloads a pinned approk release and verifies its SHA-256 first.

```sh
MCPORTAL_APPROK_BIN=/path/to/approk go test -race -count=1 -run TestContractWithRealApprok -v ./internal/approk
```
