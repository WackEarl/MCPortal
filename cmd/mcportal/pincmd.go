package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/toolpin"
	"github.com/WackEarl/mcportal/internal/unlock"
)

const pinUsage = `usage:
  mcportal pin list [--server SERVER]
  mcportal pin show --server SERVER --tool TOOL
  mcportal pin approve --server SERVER --tool TOOL [--hash HASH]
  mcportal pin approve --server SERVER --all
  mcportal pin revoke --server SERVER [--tool TOOL]
`

// pinHashLen is the length of the hash that --hash takes: the whole hash, as
// "pin show" prints it. A prefix would bind the approval to far fewer bits than
// the server can search for (it knows the definition that is being read).
const pinHashLen = 64

var hexHash = regexp.MustCompile(`^[0-9a-f]+$`)

// pinCmd is the operator's side of tool pinning: it shows what the servers with
// "pinTools" list against what was approved and approves or revokes tools. The
// running server reads the approvals on every request, so a decision takes
// effect at once. What a server lists is read from the tool list that MCPortal
// stored at its last connect, so a server that never started has none.
func pinCmd(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, pinUsage)
		return 2
	}
	sub, args := args[0], args[1:] //nolint:gosec // len(args) > 0 is checked above
	fs := flag.NewFlagSet("pin "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	server := fs.String("server", "", "server name")
	tool := fs.String("tool", "", "tool name")
	hash := fs.String("hash", "", "approve only this definition (the start of its hash, at least 8 digits)")
	all := fs.Bool("all", false, "approve every tool that waits for an approval")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		fmt.Fprint(stderr, pinUsage)
		return 2
	}
	var run func(*pinEnv) int
	switch {
	case sub == "list" && *tool == "" && *hash == "" && !*all:
		run = func(e *pinEnv) int { return e.list(ctx, *server, stdout, stderr) }
	case sub == "show" && *server != "" && *tool != "" && *hash == "" && !*all:
		run = func(e *pinEnv) int { return e.show(ctx, *server, *tool, stdout, stderr) }
	case sub == "approve" && *server != "" && (*tool != "") != *all && (*hash == "" || *tool != ""):
		run = func(e *pinEnv) int { return e.approve(ctx, *server, *tool, *hash, stdout, stderr) }
	case sub == "revoke" && *server != "" && *hash == "" && !*all:
		run = func(e *pinEnv) int { return e.revoke(ctx, *server, *tool, stdout, stderr) }
	default:
		fmt.Fprint(stderr, pinUsage)
		return 2
	}
	env, err := openPinEnv(ctx, getenv)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer env.db.Close()
	return run(env)
}

type pinEnv struct {
	db  *store.Store
	cfg *config.Config
}

func openPinEnv(ctx context.Context, getenv func(string) string) (*pinEnv, error) {
	settings, err := config.LoadSettings(getenv)
	if err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	cfg, err := config.Load(ctx, settings.ConfigPath, os.LookupEnv, settings.ParseOptions()...)
	if err != nil {
		return nil, err
	}
	db, err := store.Open(ctx, settings.DataDir, clock.Real())
	if err != nil {
		return nil, err
	}
	return &pinEnv{db: db, cfg: cfg}, nil
}

var errNoToolList = errors.New("the tools of the server are not known yet: start the server once (call one of its tools, or wake_server), then try again")

// state is what the server lists against the approvals.
func (e *pinEnv) state(ctx context.Context, name string) ([]toolpin.Entry, *config.Server, error) {
	srv, ok := e.cfg.Servers[name]
	if !ok {
		return nil, nil, fmt.Errorf("no server %q in the config", name)
	}
	if srv.Error != "" {
		return nil, nil, fmt.Errorf("server %q has a config error: %s", name, srv.Error)
	}
	snap, err := e.db.LoadSnapshot(ctx, name, srv.StartHash())
	if errors.Is(err, store.ErrNotFound) {
		return nil, srv, errNoToolList
	}
	if err != nil {
		return nil, srv, err
	}
	var tools []*mcp.Tool
	if err := json.Unmarshal(snap.Tools, &tools); err != nil {
		return nil, srv, fmt.Errorf("the stored tool list of %q is unreadable: start the server again", name)
	}
	pins, err := e.db.ToolPins(ctx, name)
	if err != nil {
		return nil, srv, err
	}
	return toolpin.Classify(tools, pins, srv.Filter().Allowed), srv, nil
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// plain makes text from a server fit on one line of a terminal: invisible and
// direction-changing characters and escape sequences are written out.
func plain(s string) string {
	return strings.ReplaceAll(unlock.EscapeInvisible(s), "\n", `\n`)
}

func (e *pinEnv) list(ctx context.Context, only string, stdout, stderr io.Writer) int {
	names := e.cfg.Names()
	if only != "" {
		names = []string{only}
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SERVER\tTOOL\tSTATE\tHASH\tAPPROVED")
	status := 0
	for _, name := range names {
		if srv, ok := e.cfg.Servers[name]; only == "" && (!ok || !srv.PinTools || srv.Error != "") {
			continue
		}
		entries, srv, err := e.state(ctx, name)
		if errors.Is(err, errNoToolList) && only == "" {
			// A pinned server that has not started yet has nothing to approve.
			fmt.Fprintf(tw, "%s\t(tools not known yet: the server has not started)\t\t\t\n", plain(name))
			continue
		}
		if err != nil {
			_ = tw.Flush()
			fmt.Fprintf(stderr, "%s: %v\n", name, err)
			status = 1
			continue
		}
		if !srv.PinTools {
			fmt.Fprintf(tw, "%s\t(pinTools is off for this server)\t\t\t\n", plain(name))
		}
		for _, en := range entries {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", plain(name), plain(en.Name), en.State, shortHash(en.Hash), shortHash(en.PinnedHash))
		}
	}
	if err := tw.Flush(); err != nil {
		return 1
	}
	return status
}

func (e *pinEnv) entry(ctx context.Context, server, tool string, stderr io.Writer) (toolpin.Entry, bool) {
	entries, _, err := e.state(ctx, server)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return toolpin.Entry{}, false
	}
	for _, en := range entries {
		if en.Name == tool {
			return en, true
		}
	}
	fmt.Fprintf(stderr, "server %q lists no tool %q and has no approval for it\n", server, plain(tool))
	return toolpin.Entry{}, false
}

func (e *pinEnv) show(ctx context.Context, server, tool string, stdout, stderr io.Writer) int {
	en, ok := e.entry(ctx, server, tool, stderr)
	if !ok {
		return 1
	}
	fmt.Fprintf(stdout, "tool %s of server %s: %s\n", plain(en.Name), plain(server), en.State)
	if en.Hash != "" {
		fmt.Fprintf(stdout, "hash of the listed definition: %s\n", en.Hash)
	}
	if en.PinnedHash != "" {
		fmt.Fprintf(stdout, "hash of the approved definition: %s\n", en.PinnedHash)
	}
	if en.Ambiguous {
		fmt.Fprintln(stdout, "the server lists this tool more than once with different definitions: it cannot be approved until it lists it once (the first of the differing entries is shown)")
	}
	fmt.Fprintln(stdout, "(text below is written by the server: invisible characters are shown as \\uXXXX)")
	switch en.State {
	case toolpin.New:
		fmt.Fprintln(stdout, "\nlisted by the server, not approved, not served:")
		printTool(stdout, en.Live)
	case toolpin.Approved:
		fmt.Fprintln(stdout, "\napproved and listed unchanged:")
		printTool(stdout, en.Live)
	case toolpin.Gone:
		fmt.Fprintln(stdout, "\napproved, but the server does not list the tool:")
		printTool(stdout, en.Pinned)
	case toolpin.Changed:
		if en.Pinned == nil {
			fmt.Fprintln(stdout, "\nthe stored approval cannot be read; revoke it and approve the tool again. Listed now:")
			printTool(stdout, en.Live)
			break
		}
		fmt.Fprintln(stdout, "\nchanged since the approval (\"-\" approved, which is still served; \"+\" listed now, waits):")
		printChange(stdout, en.Pinned, en.Live)
	}
	return 0
}

// toolFields are the parts of a definition as text, in the order shown.
func toolFields(t *mcp.Tool) [][2]string {
	return [][2]string{
		{"title", t.Title},
		{"description", t.Description},
		{"annotations", prettyJSON(t.Annotations)},
		{"inputSchema", prettyJSON(t.InputSchema)},
		{"outputSchema", prettyJSON(t.OutputSchema)},
	}
}

func prettyJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil || string(raw) == "null" {
		return ""
	}
	var out bytes.Buffer
	if json.Indent(&out, raw, "", "  ") != nil {
		return string(raw)
	}
	return out.String()
}

func printTool(w io.Writer, t *mcp.Tool) {
	if t == nil {
		return
	}
	for _, f := range toolFields(t) {
		if f[1] == "" {
			continue
		}
		fmt.Fprintf(w, "%s:\n", f[0])
		for line := range strings.SplitSeq(unlock.EscapeInvisible(f[1]), "\n") {
			fmt.Fprintf(w, "    %s\n", line)
		}
	}
}

func printChange(w io.Writer, old, cur *mcp.Tool) {
	of, nf := toolFields(old), toolFields(cur)
	for i := range of {
		if of[i][1] == nf[i][1] {
			fmt.Fprintf(w, "%s: unchanged\n", of[i][0])
			continue
		}
		fmt.Fprintf(w, "%s:\n", of[i][0])
		for _, l := range lineDiff(splitLines(unlock.EscapeInvisible(of[i][1])), splitLines(unlock.EscapeInvisible(nf[i][1]))) {
			fmt.Fprintf(w, "  %s\n", l)
		}
	}
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// maxDiffLines is the number of lines per side up to which lineDiff compares
// line by line. The definitions come from the server that is not trusted, and
// the comparison needs memory in the product of the two line counts.
const maxDiffLines = 2000

// lineDiff returns the lines of a and b with "- ", "+ " or "  " in front: a
// longest-common-subsequence diff, enough for definitions of some hundred
// lines. Longer ones are shown as removed and added as a whole.
func lineDiff(a, b []string) []string {
	if len(a) > maxDiffLines || len(b) > maxDiffLines {
		var out []string
		for _, l := range a {
			out = append(out, "- "+l)
		}
		for _, l := range b {
			out = append(out, "+ "+l)
		}
		return out
	}
	// lcs[i][j] is the length of the longest common subsequence of a[i:], b[j:].
	lcs := make([][]int, len(a)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(b)+1)
	}
	for i := range slices.Backward(a) {
		for j := range slices.Backward(b) {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	var out []string
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			out = append(out, "  "+a[i])
			i++
			j++
		case lcs[i+1][j] >= lcs[i][j+1]:
			out = append(out, "- "+a[i])
			i++
		default:
			out = append(out, "+ "+b[j])
			j++
		}
	}
	for ; i < len(a); i++ {
		out = append(out, "- "+a[i])
	}
	for ; j < len(b); j++ {
		out = append(out, "+ "+b[j])
	}
	return out
}

// approve stores the definition the server lists as approved: one tool (with
// --hash only if it is still the definition that was reviewed) or every tool
// that waits.
func (e *pinEnv) approve(ctx context.Context, server, tool, hash string, stdout, stderr io.Writer) int {
	entries, srv, err := e.state(ctx, server)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if hash != "" && (len(hash) != pinHashLen || !hexHash.MatchString(hash)) {
		fmt.Fprintf(stderr, "--hash must be the whole hash that \"pin show\" prints: %d lowercase hex digits\n", pinHashLen)
		return 2
	}
	var todo []toolpin.Entry
	for _, en := range entries {
		if (en.State != toolpin.New && en.State != toolpin.Changed) || (tool != "" && en.Name != tool) {
			continue
		}
		todo = append(todo, en)
	}
	if tool != "" {
		if len(todo) == 0 {
			fmt.Fprintf(stderr, "tool %q of server %q does not wait for an approval (unknown, approved already, or not listed)\n", plain(tool), server)
			return 1
		}
		if hash != "" && todo[0].Hash != hash {
			fmt.Fprintf(stderr, "the server lists another definition of %q now (hash %s); review it with \"mcportal pin show\"\n", plain(tool), shortHash(todo[0].Hash))
			return 1
		}
	}
	if len(todo) == 0 {
		fmt.Fprintln(stdout, "nothing waits for an approval")
		return 0
	}
	if !srv.PinTools {
		fmt.Fprintf(stderr, "note: pinTools is off for server %q; the approvals apply when you turn it on\n", server)
	}
	status := 0
	for _, en := range todo {
		if en.Ambiguous {
			fmt.Fprintf(stderr, "tool %s: the server lists it more than once with different definitions, so it cannot be approved\n", plain(en.Name))
			status = 1
			continue
		}
		def, h, err := toolpin.Of(en.Live)
		if err != nil || h != en.Hash {
			fmt.Fprintf(stderr, "tool %s: its definition cannot be pinned\n", plain(en.Name))
			status = 1
			continue
		}
		pin := store.ToolPin{Server: server, Tool: en.Name, Hash: h, Definition: def}
		if err := e.db.ApproveToolPin(ctx, pin, en.PinnedHash, "cli"); err != nil {
			fmt.Fprintf(stderr, "tool %s: %v\n", plain(en.Name), err)
			status = 1
			continue
		}
		fmt.Fprintf(stdout, "approved %s on %s (hash %s)\n", plain(en.Name), plain(server), shortHash(h))
	}
	return status
}

func (e *pinEnv) revoke(ctx context.Context, server, tool string, stdout, stderr io.Writer) int {
	n, err := e.db.RevokeToolPins(ctx, server, tool, "cli")
	if err != nil {
		fmt.Fprintln(stderr, "revoke:", err)
		return 1
	}
	fmt.Fprintf(stdout, "revoked %d approvals\n", n)
	return 0
}
