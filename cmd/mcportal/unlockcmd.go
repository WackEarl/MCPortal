package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"text/tabwriter"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/unlock"
)

const unlockUsage = `usage:
  mcportal unlock list
  mcportal unlock grant REQUEST-ID [--minutes N]
  mcportal unlock grant --bot BOT --server SERVER --tool TOOL --minutes N
  mcportal unlock deny REQUEST-ID
  mcportal unlock revoke --server SERVER [--bot BOT]
`

// cliEnv is what the CLI commands work on: the store and the unlock
// service with the limits of the current config.
type cliEnv struct {
	db  *store.Store
	svc *unlock.Service
}

func openCLI(ctx context.Context, getenv func(string) string, needConfig bool) (*cliEnv, error) {
	settings, err := config.LoadSettings(getenv)
	if err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	limits := func(string) (int, bool) { return 0, false }
	var toolLocked func(server, tool string) bool
	if needConfig {
		cfg, err := config.Load(ctx, settings.ConfigPath, os.LookupEnv, settings.ParseOptions()...)
		if err != nil {
			return nil, err
		}
		limits = func(server string) (int, bool) {
			s, ok := cfg.Servers[server]
			if !ok || s.Error != "" || s.Unlock == nil {
				return 0, false
			}
			return s.Unlock.MaxMinutes, true
		}
		toolLocked = func(server, tool string) bool {
			s, ok := cfg.Servers[server]
			// The CLI does not know the tool list: with lockUnlessReadOnly every
			// tool may be locked. A tool that an unlock rule is about is locked for
			// some calls.
			return ok && s.Error == "" && (s.Locked(tool, false) || s.HasRules(tool))
		}
	}
	db, err := store.Open(ctx, settings.DataDir, clock.Real())
	if err != nil {
		return nil, err
	}
	return &cliEnv{db: db, svc: unlock.New(unlock.Options{Store: db, Limits: limits, ToolLocked: toolLocked})}, nil
}

// unlockCmd is the emergency path without password page and approk.
func unlockCmd(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, unlockUsage)
		return 2
	}
	sub, args := args[0], args[1:] //nolint:gosec // len(args) > 0 is checked above
	fs := flag.NewFlagSet("unlock "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	minutes := fs.Int("minutes", 0, "duration in minutes (capped to the server's maxMinutes)")
	bot := fs.String("bot", "", "bot name")
	server := fs.String("server", "", "server name")
	tool := fs.String("tool", "", "tool the time window is for (a window covers one tool)")
	var id string
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		id, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		fmt.Fprint(stderr, unlockUsage)
		return 2
	}
	env, err := openCLI(ctx, getenv, sub == "grant")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer env.db.Close()
	switch {
	case sub == "list" && id == "":
		return listUnlocks(ctx, env, stdout, stderr)
	case sub == "grant" && id != "":
		var m *int
		if *minutes > 0 {
			m = minutes
		}
		return reportDecision(env.svc.Decide(ctx, id, true, m, "cli", "cli"))(stdout, stderr)
	case sub == "grant" && *bot != "" && *server != "":
		g, err := env.svc.GrantInAdvance(ctx, *bot, *server, *tool, *minutes, "cli", "cli")
		if err != nil {
			fmt.Fprintln(stderr, "grant:", err)
			return 1
		}
		fmt.Fprintf(stdout, "granted %s on %s (tool %s) until %s\n", g.Bot, g.Server, g.Tool, g.ExpiresAt.Format(time.RFC3339))
		return 0
	case sub == "deny" && id != "":
		return reportDecision(env.svc.Decide(ctx, id, false, nil, "cli", "cli"))(stdout, stderr)
	case sub == "revoke" && *server != "" && id == "":
		n, err := env.db.RevokeGrants(ctx, *bot, *server, "cli")
		if err != nil {
			fmt.Fprintln(stderr, "revoke:", err)
			return 1
		}
		fmt.Fprintf(stdout, "revoked %d grants\n", n)
		return 0
	}
	fmt.Fprint(stderr, unlockUsage)
	return 2
}

func reportDecision(r store.UnlockRequest, err error) func(stdout, stderr io.Writer) int {
	return func(stdout, stderr io.Writer) int {
		switch {
		case errors.Is(err, store.ErrNotFound):
			fmt.Fprintln(stderr, "no such request")
			return 1
		case errors.Is(err, store.ErrNotPending):
			fmt.Fprintln(stderr, "the request is not pending any more (decided or expired)")
			return 1
		case err != nil:
			fmt.Fprintln(stderr, "decide:", err)
			return 1
		}
		fmt.Fprintf(stdout, "%s: %s on %s (request %s)\n", r.State, r.Bot, r.Server, r.ID)
		return 0
	}
}

func listUnlocks(ctx context.Context, env *cliEnv, stdout, stderr io.Writer) int {
	reqs, err := env.db.ListRequests(ctx, true)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	grants, err := env.db.ListGrants(ctx)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "PENDING REQUEST\tCODE\tBOT\tSERVER\tTOOL\tMINUTES\tEXPIRES")
	for _, r := range reqs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n", r.ID, r.Code, r.Bot, r.Server, r.Tool, r.Minutes, r.ExpiresAt.Format(time.RFC3339))
	}
	fmt.Fprintln(tw, "\nGRANT\tKIND\tBOT\tSERVER\tTOOL\tVIA\tEXPIRES")
	for _, g := range grants {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", g.ID, g.Kind, g.Bot, g.Server, g.Tool, g.Via, g.ExpiresAt.Format(time.RFC3339))
	}
	if err := tw.Flush(); err != nil {
		return 1
	}
	return 0
}

// auditCmd prints the newest audit entries.
func auditCmd(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	limit := fs.Int("limit", 50, "number of entries")
	bot := fs.String("bot", "", "only entries of this bot")
	if err := fs.Parse(args); err != nil || *limit < 1 {
		return 2
	}
	env, err := openCLI(ctx, getenv, false)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer env.db.Close()
	entries, err := env.db.ListAudit(ctx, *limit, *bot)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TIME\tEVENT\tACTOR\tBOT\tSERVER\tTOOL\tREQUEST\tDETAIL")
	for _, e := range entries {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.At.Format(time.RFC3339), e.Event, e.Actor, e.Bot, e.Server, e.Tool, e.RequestID, e.Detail)
	}
	if err := tw.Flush(); err != nil {
		return 1
	}
	return 0
}
