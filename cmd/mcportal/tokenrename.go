package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/store"
)

const renameUsage = "usage: mcportal token rename OLD NEW [--config FILE] [--yes]"

// tokenRenameCmd gives a bot a new name; its token stays (SPEC 12.3c). It
// reads the config and never writes it. Exit code 0: renamed; 1: refused,
// nothing changed; 2: usage error, or the access of the two names differs and
// --yes is missing (nothing changed).
func tokenRenameCmd(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := flag.NewFlagSet("token rename", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	path := fs.String("config", "", "config file (default: MCPORTAL_CONFIG or /config/mcp.json)")
	yes := fs.Bool("yes", false, "rename although the access of the two names differs")
	// The flags may stand before, between and after the two names.
	var names []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			fmt.Fprintln(stderr, renameUsage)
			return 2
		}
		if fs.NArg() == 0 {
			break
		}
		names = append(names, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if len(names) != 2 {
		fmt.Fprintln(stderr, renameUsage)
		return 2
	}
	oldName, newName := names[0], names[1]
	if !auth.ValidBotName(oldName) || !auth.ValidBotName(newName) {
		fmt.Fprintln(stderr, "bot names use a-z, 0-9, _ and -, start with a letter or digit and have at most 64 characters")
		return 2
	}
	if oldName == newName {
		fmt.Fprintln(stderr, "the old and the new name are the same")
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
		fmt.Fprintln(stderr, "refused: the config is read to check the access of the new name; use --config FILE or MCPORTAL_CONFIG")
		return 1
	}
	env, err := openCLI(ctx, getenv, false)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer env.db.Close()

	if msg := renameRefusal(ctx, env.db, cfg, oldName, newName); msg != "" {
		fmt.Fprintln(stderr, "refused: "+msg)
		return 1
	}

	from := cfg.Access.Summary(oldName, cfg.Names())
	to := cfg.Access.Summary(newName, cfg.Names())
	_, fromPrint := from.Encode()
	_, toPrint := to.Encode()
	if fromPrint != toPrint {
		fmt.Fprintf(stderr, "access of %s: %s\naccess of %s: %s\n", oldName, from.Describe(), newName, to.Describe())
		if !*yes {
			fmt.Fprintln(stderr, "the access differs: nothing was changed; run again with --yes to rename anyway")
			return 2
		}
	}

	if _, err := env.db.RenameClient(ctx, oldName, newName, "cli"); err != nil {
		switch {
		case errors.Is(err, store.ErrExists):
			fmt.Fprintf(stderr, "refused: a bot %s exists or existed\n", newName)
		case errors.Is(err, store.ErrNotFound):
			fmt.Fprintf(stderr, "refused: no active bot %s\n", oldName)
		default:
			fmt.Fprintln(stderr, err)
		}
		return 1
	}
	fmt.Fprintf(stderr, "renamed %s to %s; the token is unchanged, the bot's connector needs no change\n", oldName, newName)
	if _, ok := cfg.Access.Entry(oldName); ok {
		fmt.Fprintf(stderr, "the config still has bots.%s: remove it\n", oldName)
	}
	for _, r := range cfg.Events {
		if slices.Contains(r.Bots, oldName) {
			fmt.Fprintf(stderr, "the config still lists %s in events.%s.bots: replace or remove it\n", oldName, r.Name)
		}
	}
	fmt.Fprintf(stdout, "renamed %s to %s\n", oldName, newName)
	return 0
}

// renameRefusal checks everything that is known before the change and
// returns why the rename must not happen, or "".
func renameRefusal(ctx context.Context, db *store.Store, cfg *config.Config, oldName, newName string) string {
	clients, err := db.ListClients(ctx)
	if err != nil {
		return err.Error()
	}
	oldActive := false
	for _, c := range clients {
		switch {
		case c.Name == newName && c.Disabled:
			return fmt.Sprintf("a revoked bot %s exists; its history stays under that name, choose another name", newName)
		case c.Name == newName:
			return fmt.Sprintf("bot %s exists", newName)
		case c.Name == oldName && !c.Disabled:
			oldActive = true
		}
	}
	if !oldActive {
		return "no active bot " + oldName
	}
	if _, ok := cfg.Access.Entry(oldName); ok {
		if _, ok := cfg.Access.Entry(newName); !ok {
			return fmt.Sprintf("bots.%s has an entry but bots.%s has none, so %s would get the defaultRole or no restriction; add the entry first (see \"mcportal access --bot %s\")", oldName, newName, newName, newName)
		}
	}
	for _, p := range cfg.Provision {
		if p.Name == oldName {
			return fmt.Sprintf("provision.bots.%s is still in the config: rename that key to %s first, or the next start fails (the token already belongs to another bot)", oldName, newName)
		}
	}
	return ""
}
