package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/WackEarl/mcportal/internal/config"
)

const accessUsage = "usage: mcportal access --bot NAME [--config FILE]"

// accessCmd is the dry run of the access rules: it shows which servers a bot
// may use and why not, from the config file alone (no token, no database, no
// connection). Only for the servers with bot variables it also reads the secret
// files that they name, to show whether they can be resolved for the bot.
// Exit code 0: shown; 1: the config is unusable, the entry or role of the bot
// has a mistake (the bot gets no servers), or a server with bot variables cannot
// be resolved for the bot; 2: usage error.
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
// each server of the config (allow, or deny with the reason), and for the
// servers that the bot may use the instance of each template and the tool
// filters. It returns the exit code.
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
	code := 0
	for _, name := range allowed {
		s := cfg.Servers[name]
		if (s.PerBot || s.BrokenTemplate) && !printInstance(w, width, cfg, name, bot) {
			code = 1
		}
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
	return code
}

// printInstance writes the "instance" line of a template server (one with
// ${bot.…} references): whether it can be resolved for bot, and which other bots
// of the config would share the instance. It reports whether it can. The line
// names bots, fields and files, never a resolved value.
func printInstance(w io.Writer, width int, cfg *config.Config, server, bot string) bool {
	hash, err := instanceHash(cfg, server, bot)
	if err != nil {
		fmt.Fprintf(w, "instance %-*s  error %v\n", width, server, err)
		return false
	}
	var shared []string
	for _, other := range cfg.Access.Bots() {
		if other == bot || !cfg.Access.Decide(other, server).Allowed {
			continue
		}
		// A bot that cannot be resolved has no instance to share.
		if h, err := instanceHash(cfg, server, other); err == nil && h == hash {
			shared = append(shared, other)
		}
	}
	if len(shared) == 0 {
		fmt.Fprintf(w, "instance %-*s  ok\n", width, server)
		return true
	}
	fmt.Fprintf(w, "instance %-*s  ok shared with: %s\n", width, server, strings.Join(shared, ", "))
	return true
}

// instanceHash resolves a template server for bot, as the supervisor does, and
// returns the start hash: bots with the same hash share an instance. It is for
// comparing only and must not be shown.
func instanceHash(cfg *config.Config, server, bot string) (string, error) {
	s := cfg.Servers[server]
	if s.Error != "" { // out of service for every bot (ForBot does not look at it)
		return "", errors.New(s.Error)
	}
	role, labels, err := cfg.Access.Vars(bot)
	if err != nil {
		return "", err
	}
	inst, _, err := s.ForBot(config.BotVars{Name: bot, Role: role, Labels: labels})
	if err != nil {
		return "", err
	}
	return inst.StartHash(), nil
}

// printToolRule writes one "tools" line: the patterns of one list of one origin.
func printToolRule(w io.Writer, width int, server, kind string, patterns []string, origin string) {
	if len(patterns) == 0 {
		return
	}
	fmt.Fprintf(w, "tools  %-*s  %s %s (%s)\n", width, server, kind, strings.Join(patterns, ", "), origin)
}
