package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/WackEarl/mcportal/internal/config"
)

const accessUsage = "usage: mcportal access --bot NAME [--config FILE]"

// accessCmd is the dry run of the access rules: it shows which servers a bot
// may use and why not, from the config file alone (no token, no database).
// Exit code 0: shown; 1: the config is unusable or the entry or role of the
// bot has a mistake (the bot gets no servers); 2: usage error.
func accessCmd(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := flag.NewFlagSet("access", flag.ContinueOnError)
	fs.SetOutput(stderr)
	bot := fs.String("bot", "", "bot name")
	path := fs.String("config", "", "config file (default: MCPORTAL_CONFIG or /config/mcp.json)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if extraArguments(stderr, fs.Args(), accessUsage) {
		return 2
	}
	if *bot == "" {
		fmt.Fprintln(stderr, accessUsage)
		return 2
	}
	settings, err := config.LoadSettings(getenv)
	if err != nil {
		fmt.Fprintln(stderr, "settings:", err)
		return 2
	}
	if *path == "" {
		*path = settings.ConfigPath
	}
	cfg, err := config.Load(ctx, *path, os.LookupEnv, settings.ParseOptions()...)
	if err != nil {
		fmt.Fprintln(stderr, "config:", err)
		return 1
	}
	return printAccess(stdout, cfg, *bot)
}

// printAccess writes the lines of the dry run for bot: a header, one line for
// each server of the config (allow, or deny with the reason) and the tool
// filters of the servers that the bot may use. It returns the exit code.
func printAccess(w io.Writer, cfg *config.Config, bot string) int {
	v := cfg.Access.View(bot)
	switch {
	case v.Error != "":
		fmt.Fprintf(w, "bot %s error: %s\n", bot, v.Error)
		return 1
	case v.Unrestricted:
		fmt.Fprintf(w, "bot %s role - (no entry: all servers allowed)\n", bot)
	case v.Legacy:
		fmt.Fprintf(w, "bot %s role - (list of servers in the bot entry)\n", bot)
	default:
		fmt.Fprintf(w, "bot %s role %s\n", bot, v.Role)
	}
	names := cfg.Names()
	width := 0
	for _, name := range names {
		width = max(width, len(name))
	}
	var allowed []string
	for _, name := range names {
		d := cfg.Access.Decide(bot, name)
		if d.Allowed {
			fmt.Fprintf(w, "allow  %s\n", name)
			allowed = append(allowed, name)
			continue
		}
		fmt.Fprintf(w, "deny   %-*s  %s\n", width, name, d.Reason)
	}
	for _, name := range allowed {
		sources := []config.ToolSource{}
		if allow, deny := cfg.Servers[name].Filter().Patterns(); len(allow)+len(deny) > 0 {
			sources = append(sources, config.ToolSource{Origin: "server", Allow: allow, Deny: deny})
		}
		sources = append(sources, cfg.Access.ToolSources(bot, name)...)
		for _, s := range sources {
			printToolRule(w, width, name, "allow", s.Allow, s.Origin)
			printToolRule(w, width, name, "deny", s.Deny, s.Origin)
		}
	}
	return 0
}

// printToolRule writes one "tools" line: the patterns of one list of one origin.
func printToolRule(w io.Writer, width int, server, kind string, patterns []string, origin string) {
	if len(patterns) == 0 {
		return
	}
	fmt.Fprintf(w, "tools  %-*s  %s %s (%s)\n", width, server, kind, strings.Join(patterns, ", "), origin)
}
