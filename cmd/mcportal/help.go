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
	"doctor": `usage: mcportal doctor

Check the installation: the separation of the stdio servers, permissions,
runtimes, Docker, kernel hardening and the secret files of the startup
provisioning. It takes no flags.

exit codes:
  0  nothing failed (warnings are possible)
  1  at least one check failed
  2  usage error or unusable settings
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
flags (grant, revoke):
  --minutes N     duration in minutes (capped to the server's maxMinutes)
  --bot BOT       bot name
  --server SERVER server name
`,
	"token": tokenUsage,
	"audit": `usage: mcportal audit [--limit N] [--bot BOT]

Print the newest audit entries.

flags:
  --limit N  number of entries (default 50)
  --bot BOT  only entries of this bot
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
