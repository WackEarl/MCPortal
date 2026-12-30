package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/WackEarl/mcportal/internal/parity"
)

// parityCmd compares the previous hub with MCPortal through their
// meta-tools (docs/migration.md). Exit code 0: no differences that break
// bots; 1: differences or an error; 2: usage error.
func parityCmd(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := flag.NewFlagSet("parity", flag.ContinueOnError)
	fs.SetOutput(stderr)
	prevURL := fs.String("previous", "", "URL of the previous hub's endpoint (required)")
	nextURL := fs.String("next", "", "URL of MCPortal's /hub (required)")
	callsFile := fs.String("calls", "", "JSON file with read calls to make on both hubs: [{\"server\", \"tool\", \"arguments\"}]")
	allTools := fs.Bool("all-tools", false, "compare the tools of every server, not only of servers that are up on both hubs (may start servers)")
	const usage = "usage: mcportal parity --previous URL --next URL [--calls FILE] [--all-tools]"
	fs.Usage = func() {
		fmt.Fprintln(stderr, usage)
		fmt.Fprintln(stderr, "tokens: MCPORTAL_PARITY_PREVIOUS_TOKEN and MCPORTAL_PARITY_NEXT_TOKEN (or *_FILE)")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if extraArguments(stderr, fs.Args(), usage) {
		return 2
	}
	if *prevURL == "" || *nextURL == "" {
		fs.Usage()
		return 2
	}
	prevToken, err := secretEnv(getenv, "MCPORTAL_PARITY_PREVIOUS_TOKEN")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	nextToken, err := secretEnv(getenv, "MCPORTAL_PARITY_NEXT_TOKEN")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	var calls []parity.Call
	if *callsFile != "" {
		b, err := os.ReadFile(*callsFile)
		if err != nil {
			fmt.Fprintln(stderr, "calls:", err)
			return 2
		}
		if err := json.Unmarshal(b, &calls); err != nil {
			fmt.Fprintln(stderr, "calls:", err)
			return 2
		}
	}
	findings, err := parity.Run(ctx, parity.Options{
		Previous: parity.Endpoint{URL: *prevURL, Token: prevToken},
		Next:     parity.Endpoint{URL: *nextURL, Token: nextToken},
		Calls:    calls, AllTools: *allTools,
	})
	counts := map[parity.Level]int{}
	for _, f := range findings {
		counts[f.Level]++
		fmt.Fprintf(stdout, "%-4s %s: %s\n", f.Level, oneLine(f.Area), oneLine(f.Detail))
	}
	if err != nil {
		fmt.Fprintln(stderr, "parity:", oneLine(err.Error()))
		return 1
	}
	fmt.Fprintf(stdout, "%d same, %d info, %d differences\n", counts[parity.Same], counts[parity.Info], counts[parity.Diff])
	fmt.Fprintln(stdout, "still by hand: one unlock through approk and one through the password page (docs/migration.md)")
	if parity.Differs(findings) {
		return 1
	}
	return 0
}

// secretEnv reads NAME or the file named by NAME_FILE.
func secretEnv(getenv func(string) string, name string) (string, error) {
	if f := getenv(name + "_FILE"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return "", fmt.Errorf("%s_FILE: %w", name, err)
		}
		v := strings.TrimSpace(string(b))
		if v == "" {
			return "", fmt.Errorf("%s_FILE: the file is empty", name)
		}
		return v, nil
	}
	if v := getenv(name); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("%s (or %s_FILE) is not set", name, name)
}
