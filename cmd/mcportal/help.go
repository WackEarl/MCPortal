package main

import (
	"fmt"
	"io"
)

// commandHelp is the help text of each command, printed to stdout with exit
// code 0 for "mcportal <command> --help" and "mcportal help <command>".
// Commands that take flags list them here; the tests keep the lists and the
// flag sets in step.
//
//nolint:gosec // G101: usage texts, not credentials
var commandHelp = map[string]string{
	"serve": `usage: mcportal serve

Run the server. It takes no flags; everything is set through MCPORTAL_*
environment variables (see README.md, "Configuration").

At start it creates the operator password (MCPORTAL_OPERATOR_PASSWORD_FILE)
and the bots listed under "provision" in mcp.json from files, when they do
not exist yet. Existing ones are never changed.
`,
	"validate": `usage: mcportal validate [--config FILE]

Check the config and list warnings, including a config file that the stdio
servers could read. It also reads the secret files of the startup
provisioning and reports a missing or unusable one as an error and a file
that other users can read as a warning (never their content).

flags:
  --config FILE  config file (default: MCPORTAL_CONFIG or /config/mcp.json)

exit codes:
  0  all servers usable
  1  at least one server has a config error, or the file is unusable, or a
     secret file of the provisioning is unusable
  2  usage error or unusable settings
`,
	"access": `usage: mcportal access --bot NAME [--config FILE]

Dry run of the access rules: show which servers the bot may use, from the
config file alone (no token, no database, no connection). It prints a header and one line for
each server of the config, sorted: "allow", or "deny" with the reason (the
pattern and the role or bot entry it comes from, or "not in allow"). Below
those, "tools" lines show the tool filters (allow or deny patterns, each with
where it comes from) of the servers the bot may use.

For each server with bot variables (${bot....}) that the bot may use, an
"instance" line shows whether it can be resolved for the bot: "ok", with
"shared with: ..." if other bots of the config would use the same instance, or
"error" with the reason. For this the secret files that these servers name are
read; no value of them is printed.

A bot without an entry gets the defaultRole; without a defaultRole it is not
restricted. A bot whose entry or role has a mistake gets no servers: the
command prints "bot NAME error: ..." and exits with 1.

flags:
  --bot NAME     bot name
  --config FILE  config file (default: MCPORTAL_CONFIG or /config/mcp.json)

exit codes:
  0  shown
  1  the config is unusable, the entry or the role of the bot has a mistake, or
     a server with bot variables cannot be resolved for the bot
  2  usage error or unusable settings
`,
	"doctor": `usage: mcportal doctor

Check the installation: the separation of the stdio servers, permissions,
runtimes, Docker, kernel hardening and the secret files of the startup
provisioning. It takes no flags.

exit codes:
  0  nothing failed (warnings are possible)
  1  at least one check failed
  2  usage error or unusable settings
`,
	"packages": packagesUsage + `
Servers with "package" in mcp.json start from a package that is installed once
into MCPORTAL_PACKAGES, at the exact version of the config and from the hashes
in the lock file. MCPortal installs them by itself at start; these commands do
it ahead of time (for an image build or a deployment), show the state and
remove versions that no server uses any more.

install: install the packages of the named servers (default: all) and check
that each has an executable to start.
prune: remove the install directories that no server of the config uses. Lock
entries stay, so that a removed version can be installed again from the same
hashes.

flags:
  --config FILE  config file (default: MCPORTAL_CONFIG or /config/mcp.json)
  --dry-run      (prune) only list what would be removed

exit codes:
  0  done
  1  an install failed, or the config is unusable
  2  usage error or unknown server
`,
	"update": `usage: mcportal update [--config FILE] [--install] [server...]

Ask the registries for the newest stable version of the packages of the named
servers (default: all servers with "package") and show it next to the version
in the config, with the line to change. The config is never changed.

With --install the new versions are installed next to the current ones, so that
switching (one edited line) needs no download and going back is the same edit:
the old version stays until "mcportal packages prune".

flags:
  --config FILE  config file (default: MCPORTAL_CONFIG or /config/mcp.json)
  --install      install the newer versions

exit codes:
  0  done (also when updates are available)
  1  a lookup or an install failed, or the config is unusable
  2  usage error or unknown server
`,
	"healthcheck": `usage: mcportal healthcheck

Ask the running server on MCPORTAL_LISTEN for /livez. It is the health check
of the container image and takes no flags.

exit codes:
  0  the server answered 200
  1  no answer or another status
  2  usage error or unusable settings
`,
	"parity": `usage: mcportal parity --previous URL --next URL [--calls FILE] [--all-tools]

Compare the previous hub with MCPortal through their meta-tools (see
docs/migration.md).

flags:
  --previous URL  URL of the previous hub's endpoint (required)
  --next URL      URL of MCPortal's /hub (required)
  --calls FILE    JSON file with read calls to make on both hubs:
                  [{"server", "tool", "arguments"}]
  --all-tools     compare the tools of every server, not only of servers that
                  are up on both hubs (may start servers)

tokens: MCPORTAL_PARITY_PREVIOUS_TOKEN and MCPORTAL_PARITY_NEXT_TOKEN (or *_FILE)

exit codes:
  0  no differences that break bots
  1  differences or an error
  2  usage error
`,
	"unlock": unlockUsage + `
"show" prints a request with the arguments of a single call (canonical JSON,
invisible and control characters written as \uXXXX). "grant REQUEST-ID" of a
single call prints the call and grants nothing until you repeat the command
with --yes, so that a script cannot grant what nobody read; a time window
(--minutes N) needs no --yes. A single call whose arguments are too large to
show cannot be granted as a single call, only as a time window.

"revoke" ends the grants of every tool of the server; there is no revoke for one
tool. An option that a subcommand does not take is an error.

flags (grant; revoke takes --server and --bot):
  --minutes N     duration in minutes (capped to the server's maxMinutes)
  --bot BOT       bot name
  --server SERVER server name
  --tool TOOL     tool the time window is for (grant without a request)
  --yes           grant a single call whose arguments you have read (grant)

exit codes:
  0  done
  1  error (no such request, not pending, arguments too large to show, ...)
  2  usage error, or "grant REQUEST-ID" of a single call without --yes
`,
	"pin": pinUsage + `
Tool pinning ("pinTools": true on a server): only tool definitions that the
operator approved reach a bot. "list" shows what each pinned server lists
against the approvals (approved, changed, new, gone), "show" prints a tool
with what changed since its approval, "approve" confirms the definition the
server lists now, and "revoke" takes an approval back. A running MCPortal
reads the approvals on every request. The tools come from the list that
MCPortal stored at the last start of the server.

States: approved (listed as approved), changed (listed differently; the
approved definition is still served), new (not approved, not served), gone
(approved, no longer listed).

flags:
  --server SERVER server name
  --tool TOOL     tool name
  --hash HASH     approve only if the server still lists the definition with
                  this hash (the whole hash, as "pin show" prints it)
  --all           approve every tool that waits for an approval
`,
	"token": tokenUsage,
	"audit": `usage: mcportal audit [--limit N] [--bot BOT]

Print the newest audit entries.

flags:
  --limit N  number of entries (default 50)
  --bot BOT  only entries of this bot

exit codes:
  0  done
  1  error
  2  usage error
`,
	"passwd": `usage: mcportal passwd

Set the operator password of the password page. It reads the new password
twice from stdin (without echo on a terminal) and ends all sessions.
`,
	"totp": totpUsage,
	"version": `usage: mcportal version

Print the version.
`,
}

// helpRequested reports whether args ask for help: -h or --help before a
// "--" terminator.
func helpRequested(args []string) bool {
	for _, a := range args {
		switch a {
		case "--":
			return false
		case "-h", "--help", "-help":
			return true
		}
	}
	return false
}

// printCommandHelp prints the help of command to stdout. It returns false
// when there is no such command.
func printCommandHelp(stdout io.Writer, command string) bool {
	text, ok := commandHelp[command]
	if ok {
		fmt.Fprint(stdout, text)
	}
	return ok
}
