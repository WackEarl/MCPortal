package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/unlock"
)

const unlockUsage = `usage:
  mcportal unlock list
  mcportal unlock show REQUEST-ID
  mcportal unlock grant REQUEST-ID [--minutes N] [--yes]
  mcportal unlock grant --bot BOT --server SERVER --tool TOOL --minutes N
  mcportal unlock deny REQUEST-ID
  mcportal unlock revoke --server SERVER [--bot BOT]
`

// unlockOptions are the options that each subcommand of "unlock" takes; for
// "grant" those of the form with a request ID.
var unlockOptions = map[string][]string{
	"list":   nil,
	"show":   nil,
	"grant":  {"minutes", "yes"},
	"deny":   nil,
	"revoke": {"server", "bot"},
}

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
	var maxTools func(server string) int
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
		maxTools = func(server string) int {
			s, ok := cfg.Servers[server]
			if !ok || s.Error != "" || s.Unlock == nil {
				return 0
			}
			return s.Unlock.ToolLimit()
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
	return &cliEnv{db: db, svc: unlock.New(unlock.Options{Store: db, Limits: limits, MaxTools: maxTools, ToolLocked: toolLocked})}, nil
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
	yes := fs.Bool("yes", false, "grant a single call whose arguments you have read (unlock show)")
	var id string
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		id, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		fmt.Fprint(stderr, unlockUsage)
		return 2
	}
	rest := fs.Args()
	if id != "" && (sub == "list" || sub == "revoke") {
		rest = []string{id} // they take no request ID
	}
	if extraArguments(stderr, rest, unlockUsage) {
		return 2
	}
	takes, known := unlockOptions[sub]
	if !known {
		fmt.Fprint(stderr, unlockUsage)
		return 2
	}
	if sub == "grant" && id == "" {
		takes = []string{"bot", "server", "tool", "minutes"}
	}
	// Refused, not ignored: "revoke --tool X" would end more than X.
	if o := foreignOption(fs, takes); o != "" {
		fmt.Fprintf(stderr, "this form of \"unlock %s\" does not take %s\n%s", sub, o, unlockUsage)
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
	case sub == "show" && id != "":
		return showUnlock(ctx, env, id, stdout, stderr)
	case sub == "grant" && id != "":
		var m *int
		if *minutes > 0 {
			m = minutes
		}
		if m == nil && !*yes {
			// A single call is bound to its arguments: show them and ask
			// again instead of granting what the operator has not read.
			if code, stop := confirmSingleCall(ctx, env, id, stdout, stderr); stop {
				return code
			}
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
		case errors.Is(err, unlock.ErrArgumentsNotShown):
			fmt.Fprintln(stderr, "the arguments of this call are too large to show, so it cannot be granted as a single call: grant a time window for the tool with --minutes N, or deny the request")
			return 1
		case err != nil:
			fmt.Fprintln(stderr, "decide:", err)
			return 1
		}
		fmt.Fprintf(stdout, "%s: %s on %s (request %s)\n", oneLine(string(r.State)), oneLine(r.Bot), oneLine(r.Server), oneLine(r.ID))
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
	fmt.Fprintln(tw, "PENDING REQUEST\tCODE\tBOT\tSERVER\tTOOL\tMINUTES\tEXPIRES\tARGUMENTS")
	for _, r := range reqs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", oneLine(r.ID), oneLine(r.Code), oneLine(r.Bot), oneLine(r.Server), oneLine(r.ToolNames()), r.Minutes, r.ExpiresAt.Format(time.RFC3339), argsSummary(r))
	}
	fmt.Fprintln(tw, "\nGRANT\tKIND\tBOT\tSERVER\tTOOL\tVIA\tEXPIRES")
	for _, g := range grants {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", oneLine(g.ID), oneLine(string(g.Kind)), oneLine(g.Bot), oneLine(g.Server), oneLine(g.Tool), oneLine(g.Via), g.ExpiresAt.Format(time.RFC3339))
	}
	if err := tw.Flush(); err != nil {
		return 1
	}
	return 0
}

// listedArguments is how many characters of a single call's arguments the
// list shows; "unlock show" has all of them.
const listedArguments = 60

// oneLine writes text that comes from a bot (a tool name, arguments) for one
// line of the terminal: invisible and control characters (an escape sequence,
// a right-to-left mark) as \uXXXX like on the password page, a line break as
// \n. Printed as it is, it could change colors, move the cursor, set the
// window title or hide the line that follows, in the output the operator
// decides by.
func oneLine(s string) string {
	return strings.ReplaceAll(unlock.EscapeInvisible(s), "\n", `\n`)
}

// argsSummary is the size and the beginning of the arguments of a single-call
// request for one line of the list. The text is written like on the password
// page (invisible and control characters as \uXXXX), so that it cannot move
// the cursor or hide anything on the operator's terminal; it is one line.
func argsSummary(r store.UnlockRequest) string {
	switch {
	case r.Minutes != 0:
		return "-"
	case !unlock.ShownInFull(r):
		return fmt.Sprintf("%d bytes, too large to show", r.ArgsSize)
	}
	text := oneLine(r.Arguments)
	if utf8.RuneCountInString(text) > listedArguments {
		text = string([]rune(text)[:listedArguments]) + "…"
	}
	return fmt.Sprintf("%d bytes: %s", r.ArgsSize, text)
}

// printRequest prints one request with its arguments in full.
func printRequest(w io.Writer, r store.UnlockRequest) {
	kind := "single call"
	if r.Minutes != 0 {
		kind = fmt.Sprintf("time window of %d minutes", r.Minutes)
	}
	fmt.Fprintf(w, "request: %s\nstate:   %s\ncode:    %s\nbot:     %s\nserver:  %s\ntool:    %s\nkind:    %s\nexpires: %s\n",
		oneLine(r.ID), oneLine(string(r.State)), oneLine(r.Code), oneLine(r.Bot), oneLine(r.Server), oneLine(r.ToolNames()), kind, r.ExpiresAt.Format(time.RFC3339))
	switch {
	case r.Minutes != 0:
	case unlock.ShownInFull(r):
		fmt.Fprintf(w, "arguments (%d bytes, canonical JSON, the grant covers exactly these):\n%s\n", r.ArgsSize, unlock.EscapeInvisible(r.Arguments))
	case r.ArgsSize > store.MaxStoredArguments:
		fmt.Fprintf(w, "arguments: %d bytes, too large to show; this call cannot be granted as a single call\n", r.ArgsSize)
	default:
		fmt.Fprintln(w, "arguments: no longer kept")
	}
}

func showUnlock(ctx context.Context, env *cliEnv, id string, stdout, stderr io.Writer) int {
	r, err := env.db.GetRequest(ctx, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		fmt.Fprintln(stderr, "no such request")
		return 1
	case err != nil:
		fmt.Fprintln(stderr, "show:", err)
		return 1
	}
	printRequest(stdout, r)
	return 0
}

// confirmSingleCall stops a grant of a single call that the operator has not
// read: it prints the call and says how to confirm. stop is false when there
// is nothing to confirm (no such request, not pending, a time window, or a call
// that cannot be shown, which Decide refuses with the way out).
func confirmSingleCall(ctx context.Context, env *cliEnv, id string, stdout, stderr io.Writer) (code int, stop bool) {
	r, err := env.db.GetRequest(ctx, id)
	if err != nil || r.State != store.StatePending || r.Minutes != 0 || !unlock.ShownInFull(r) {
		return 0, false
	}
	printRequest(stdout, r)
	fmt.Fprintln(stderr, "this grants exactly the call above, once; nothing was granted. Check the arguments and run the command again with --yes, or grant a time window with --minutes N")
	return 2, true
}

// auditCmd prints the newest audit entries.
func auditCmd(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	limit := fs.Int("limit", 50, "number of entries")
	bot := fs.String("bot", "", "only entries of this bot")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if extraArguments(stderr, fs.Args(), "usage: mcportal audit [--limit N] [--bot BOT]") {
		return 2
	}
	if *limit < 1 {
		fmt.Fprintln(stderr, "--limit must be at least 1")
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
		// Every text of an entry can come from a bot (the tool, the detail), so
		// none is printed as it is.
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.At.Format(time.RFC3339), oneLine(e.Event), oneLine(e.Actor), oneLine(e.Bot), oneLine(e.Server), oneLine(e.Tool), oneLine(e.RequestID), oneLine(e.Detail))
	}
	if err := tw.Flush(); err != nil {
		return 1
	}
	return 0
}
