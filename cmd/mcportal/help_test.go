package main

import (
	"bytes"
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// runCLI runs the command line and returns the exit code, stdout and stderr.
// A command that starts the server instead of answering would block, so the
// run has a deadline.
func runCLI(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var out, errOut bytes.Buffer
	code = run(ctx, args, strings.NewReader(""), &out, &errOut, func(string) string { return "" })
	return code, out.String(), errOut.String()
}

func TestHelpFlagPrintsHelpForEveryCommand(t *testing.T) {
	for name := range commandHelp {
		for _, flag := range []string{"--help", "-h"} {
			t.Run(name+" "+flag, func(t *testing.T) {
				code, out, errOut := runCLI(t, name, flag)
				if code != 0 {
					t.Errorf("mcportal %s %s exit code = %d, want 0 (stderr %q)", name, flag, code, errOut)
				}
				if !strings.HasPrefix(out, "usage:") || !strings.Contains(out, "mcportal "+name) {
					t.Errorf("mcportal %s %s stdout = %q, want a usage text for the command", name, flag, out)
				}
				if errOut != "" {
					t.Errorf("mcportal %s %s stderr = %q, want nothing", name, flag, errOut)
				}
			})
		}
	}
}

// TestServeHelpDoesNotStartTheServer is the regression test for "mcportal
// serve --help" starting the server: it must answer at once, even with a
// config that would make the server fail or run.
func TestServeHelpDoesNotStartTheServer(t *testing.T) {
	cfg := writeConfig(t, `{"mcpServers": {"a": {"command": "x"}}}`)
	env := func(k string) string {
		return map[string]string{"MCPORTAL_CONFIG": cfg, "MCPORTAL_DATA": testData(t)}[k]
	}
	var out, errOut bytes.Buffer
	if code := run(t.Context(), []string{"serve", "--help"}, strings.NewReader(""), &out, &errOut, env); code != 0 {
		t.Fatalf("serve --help = %d, want 0 (stderr %q)", code, errOut.String())
	}
	if strings.Contains(errOut.String(), "starting") {
		t.Errorf("serve --help logged a start: %q", errOut.String())
	}
}

func TestServeAndHealthcheckRejectArguments(t *testing.T) {
	for _, args := range [][]string{{"serve", "extra"}, {"serve", "--bogus"}, {"healthcheck", "extra"}} {
		code, out, errOut := runCLI(t, args...)
		if code != 2 || out != "" || !strings.Contains(errOut, "usage: mcportal "+args[0]) {
			t.Errorf("mcportal %v = %d, stdout %q, stderr %q; want exit 2 and a usage line on stderr", args, code, out, errOut)
		}
	}
}

func TestHelpCommand(t *testing.T) {
	code, out, _ := runCLI(t, "help", "validate")
	if code != 0 || !strings.Contains(out, "--config FILE") {
		t.Errorf("mcportal help validate = %d, %q; want 0 and the flags", code, out)
	}
	code, out, errOut := runCLI(t, "help", "bogus")
	if code != 2 || out != "" || !strings.Contains(errOut, `unknown command "bogus"`) {
		t.Errorf("mcportal help bogus = %d, stdout %q, stderr %q; want 2 and an error", code, out, errOut)
	}
	for _, args := range [][]string{{"help"}, {"--help"}, {"-h"}} {
		code, out, _ := runCLI(t, args...)
		if code != 0 || !strings.HasPrefix(out, "usage: mcportal <command>") {
			t.Errorf("mcportal %v = %d, %q; want 0 and the overview", args, code, out)
		}
	}
	if _, out, _ := runCLI(t, "help"); !strings.Contains(out, `"mcportal <command> --help"`) {
		t.Errorf("the overview does not point to the per-command help:\n%s", out)
	}
}

func TestHelpStopsAtDoubleDash(t *testing.T) {
	if helpRequested([]string{"--", "--help"}) {
		t.Error(`helpRequested("--", "--help") = true, want false`)
	}
	if !helpRequested([]string{"grant", "--bot", "x", "-h"}) {
		t.Error(`helpRequested("grant", "--bot", "x", "-h") = false, want true`)
	}
}

// TestHelpListsEveryFlag keeps the help texts in step with the flag sets: the
// flag package prints all defined flags when it is given an unknown one.
func TestHelpListsEveryFlag(t *testing.T) {
	flagLine := regexp.MustCompile(`(?m)^\s+-([A-Za-z][\w-]*)`)
	cases := map[string][]string{
		"validate": {"validate", "--no-such-flag"},
		"access":   {"access", "--no-such-flag"},
		"parity":   {"parity", "--no-such-flag"},
		"audit":    {"audit", "--no-such-flag"},
		"update":   {"update", "--no-such-flag"},
		"packages": {"packages", "prune", "--no-such-flag"},
		"unlock":   {"unlock", "grant", "--no-such-flag"},
		"pin":      {"pin", "list", "--no-such-flag"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			code, _, errOut := runCLI(t, args...)
			if code != 2 {
				t.Fatalf("mcportal %v = %d, want 2", args, code)
			}
			var flags []string
			for _, m := range flagLine.FindAllStringSubmatch(errOut, -1) {
				flags = append(flags, m[1])
			}
			if len(flags) == 0 {
				t.Fatalf("no flags found in the flag package's output:\n%s", errOut)
			}
			_, help, _ := runCLI(t, name, "--help")
			for _, f := range slices.Compact(flags) {
				if f == "no-such-flag" {
					continue
				}
				if !strings.Contains(help, "--"+f) {
					t.Errorf("mcportal %s --help does not list --%s:\n%s", name, f, help)
				}
			}
		})
	}
}
