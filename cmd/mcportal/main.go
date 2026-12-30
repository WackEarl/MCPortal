// Command mcportal is an MCP gateway: it bundles many MCP servers behind one
// endpoint.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/WackEarl/mcportal/internal/download"
)

// version is set at build time.
var version = "dev"

// commit and date are the commit hash and its time (RFC 3339), set the same way.
var (
	commit string
	date   string
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Getenv)
	stop()
	os.Exit(code)
}

const usage = `usage: mcportal <command>

commands:
  serve                     run the server
  validate [--config FILE]  check the config and list warnings
  access --bot NAME [--config FILE]  show which servers a bot may use (dry run of the roles)
  doctor                    check the installation (separation, permissions, runtimes, Docker, kernel)
  packages install|list|prune  install, list or clean up the packages of servers (see "mcportal packages")
  update [--install] [server...]  show newer versions of the servers' packages
  healthcheck               ask the running server for /livez (the image's health check)
  parity --previous URL --next URL  compare the previous hub with MCPortal (migration)
  unlock list|show|grant|deny|revoke  decide unlock requests (see "mcportal unlock")
  pin list|show|approve|revoke  approve the tools of servers with pinTools (see "mcportal pin")
  token create|list|rotate|revoke  manage the bots' tokens (see "mcportal token")
  audit [--limit N] [--bot BOT]  print the newest audit entries
  passwd                    set the operator password of the password page
  totp enable|disable       turn TOTP for the password page on or off
  version                   print the version

"mcportal <command> --help" shows the flags and exit codes of a command.
`

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	if helpRequested(args[1:]) && printCommandHelp(stdout, args[0]) {
		return 0
	}
	switch args[0] {
	case "serve":
		return serve(ctx, args[1:], stderr, getenv)
	case "validate":
		return validate(ctx, args[1:], stdout, stderr, getenv)
	case "access":
		return accessCmd(ctx, args[1:], stdout, stderr, getenv)
	case "doctor":
		return doctorCmd(ctx, args[1:], stdout, stderr, getenv)
	case "packages":
		return packagesCmd(ctx, args[1:], stdout, stderr, getenv)
	case "update":
		return updateCmd(ctx, args[1:], stdout, stderr, getenv)
	case download.Command: // started by MCPortal itself, so not in the usage
		return downloadServer(ctx, stderr, getenv)
	case "healthcheck":
		return healthcheckCmd(ctx, args[1:], stderr, getenv)
	case "parity":
		return parityCmd(ctx, args[1:], stdout, stderr, getenv)
	case "unlock":
		return unlockCmd(ctx, args[1:], stdout, stderr, getenv)
	case "pin":
		return pinCmd(ctx, args[1:], stdout, stderr, getenv)
	case "token":
		return tokenCmd(ctx, args[1:], stdout, stderr, getenv)
	case "passwd":
		return passwdCmd(ctx, args[1:], stdin, stdout, stderr, getenv)
	case "totp":
		return totpCmd(ctx, args[1:], stdin, stdout, stderr, getenv)
	case "audit":
		return auditCmd(ctx, args[1:], stdout, stderr, getenv)
	case "version", "--version":
		if extraArguments(stderr, args[1:], "usage: mcportal version") {
			return 2
		}
		fmt.Fprintln(stdout, "mcportal", version)
		return 0
	case "help", "-h", "--help":
		if len(args) > 1 && args[0] == "help" {
			if !printCommandHelp(stdout, args[1]) {
				fmt.Fprintf(stderr, "unknown command %q\n%s", args[1], usage)
				return 2
			}
			return 0
		}
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n%s", args[0], usage)
		return 2
	}
}
