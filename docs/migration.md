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

   Give the final addresses: a redirect to another origin (also `http` to `https`) is not followed, so that the tokens stay with the two hubs.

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
| `request_unlock` | Takes `tool` (the one locked tool to unlock) or `tools` (a list of up to 8 locked tools of the server, for one approval), the optional `minutes` (time window up to the server's `maxMinutes`) and the optional `reason` (one line, at most 200 characters, what the unlock is for; the operator sees it marked as written by the bot). The window covers the named tools and no other. The answer is the request (`requestId`, `code`, `expiresAt`) with `unlockUrl` (password page, if `MCPORTAL_PUBLIC_URL` is set) and `approvalUrl` (approk, if the binding is on). The link alone unlocks nothing; the user decides on the page or in approk. |
| Locked calls | Fail with the code `locked`; the answer contains the open request and its links, so bots do not need to call `request_unlock` first. |
| `toolCount` in `list_servers` | Missing until the server was started once by MCPortal; afterwards it comes from a snapshot. `list_servers` never starts a server. |
| `wake_server` on an always-connected HTTP server | An error that says the server is always running (nothing to wake). |
| Python | Servers without `--python` get CPython 3.12; 3.13 is available with `--python 3.13`. Other versions need an image built on top. |
| Servers with their own endpoint | Not in v1: every server is reachable only through `/hub`. |
| Unsupported config | `type: "sse"`, `oauth`, unknown fields inside `unlock`, a misspelling of a field that protects the server (`unlock`, `allowTools`, `denyTools`, `rateLimit`, `pinTools`, `secretScan`, `redactResults`), a setting of `unlock` given on the server itself (`maxMinutes`, `maxTools`, `lockUnlessReadOnly`, `readOnly`, `rules`) and a key that the server lists twice make that one server unavailable (`config_error`). So do a tool pattern that can match nothing (a `*` that is not at the end, a space, an empty name), an empty `allowTools`, and a header of an HTTP server whose name is invalid or given twice in different case. A misspelling of the top-level `bots`, `"bots": null` and a key that is listed twice in a top-level field or in the names under `mcpServers`, `bots` or `events` make the whole config invalid (start aborts; on reload the previous config stays and the error is in the log). Other unknown fields are ignored with a warning. See SPEC 3.1. |
| Tool filters of other clients | `tools`, `includeTools` and `excludeTools` on a server are a `config_error`, not an ignored field: other clients use these names for a tool filter (for example the MCP settings of GitHub Copilot and of the Gemini CLI), and a server that ran with all its tools visible because the field was ignored is not what the operator meant. The filter of MCPortal is `allowTools` and `denyTools`; rename the field, or remove it (a filter that lets every tool through is the default and can be left out). |
