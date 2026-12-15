# Migrating bots to MCPortal

MCPortal offers the same meta-tools as a typical MCP gateway (`list_servers`, `list_tools`, `get_tool_schema`, `call_tool`, `wake_server`, `sleep_server`, `request_unlock`, `lock_server`) and reads a Claude-style `mcp.json`. Bots move one at a time, while the previous hub keeps running.

## Checklist

1. **Parallel operation.** Run MCPortal on its own hostname next to the previous hub and mount the same `mcp.json` read-only into both. `mcportal validate` must show no errors; check its warnings (unpinned packages, unsupported fields). stdio servers then run once per hub: servers that need exclusive resources (a lock file, a single login session, a device) must not run in both at the same time.
2. **Files and paths.** Every local script, binary, wheel and data directory that `mcp.json` names must exist in the MCPortal container at the same absolute path, writable for the servers' UID where they write (see [deployment.md](deployment.md)). `mcportal doctor` must show no failures.
3. **One token per bot.** `mcportal token create <bot>`. Change the bot's connector to `https://<mcportal-host>/hub` with the header `Authorization: Bearer <token>`. Start with one pilot bot.
4. **Parity check** for each bot, with the bot's tokens of both hubs:

   ```sh
   export MCPORTAL_PARITY_PREVIOUS_TOKEN_FILE=/run/secrets/previous-token
   export MCPORTAL_PARITY_NEXT_TOKEN_FILE=/run/secrets/mcportal-token
   mcportal parity --previous https://hub.example.com/mcp --next https://mcportal.example.com/hub --calls calls.json
   ```

   `calls.json` lists one **read-only** call per server type, for example:

   ```json
   [
     {"server": "time", "tool": "get_current_time", "arguments": {"timezone": "UTC"}},
     {"server": "calendar", "tool": "list_calendars"},
     {"server": "files", "tool": "list_allowed_directories"}
   ]
   ```

   The command compares the meta-tools and their arguments, the servers with their locks, the tools of every server that is up on both hubs (`--all-tools` compares all servers and may start them), and the results of the calls. `DIFF` lines break bots and must be fixed or explained before the bot moves; `info` lines are differences that bots do not depend on. Exit code 0 means no `DIFF`.
5. **Unlock by hand.** With the pilot bot: call a locked tool, then unlock it once through approk (if the binding is on) and once on the password page, and call it again. Check the audit log (`mcportal audit --bot <bot>`).
6. **Move the remaining bots** one by one (steps 3 to 5).
7. **Way back.** Keep the previous hub unchanged for at least 7 days after the last bot moved; going back means switching the bot's connector back. Then shut it down.
8. **Update the bots' instructions** (skills, wiki): see the differences below. Open grants of the previous hub are **not** migrated; bots request new unlocks.

## Known differences

| Topic | MCPortal |
| --- | --- |
| `request_unlock` | Takes `tool` (required: the one locked tool to unlock), the optional `minutes` (time window up to the server's `maxMinutes`) and the optional `reason` (one line, at most 200 characters, what the unlock is for; the operator sees it marked as written by the bot). The window covers that tool and no other; a bot that needs several tools asks for each. The answer is the request (`requestId`, `code`, `expiresAt`) with `unlockUrl` (password page, if `MCPORTAL_PUBLIC_URL` is set) and `approvalUrl` (approk, if the binding is on). The link alone unlocks nothing; the user decides on the page or in approk. |
| Locked calls | Fail with the code `locked`; the answer contains the open request and its links, so bots do not need to call `request_unlock` first. |
| `toolCount` in `list_servers` | Missing until the server was started once by MCPortal; afterwards it comes from a snapshot. `list_servers` never starts a server. |
| `wake_server` on an always-connected HTTP server | An error that says the server is always running (nothing to wake). |
| Python | Servers without `--python` get CPython 3.12; 3.13 is available with `--python 3.13`. Other versions need an image built on top. |
| Servers with their own endpoint | Not in v1: every server is reachable only through `/hub`. |
| Unsupported config | `type: "sse"`, `oauth` and unknown fields inside `unlock` make that one server unavailable (`config_error`); other unknown fields are ignored with a warning. |
