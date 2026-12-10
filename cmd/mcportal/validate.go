package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/WackEarl/mcportal/internal/config"
)

// validate checks the config. Exit code 0: all servers usable; 1: at least
// one server has a config error or the file is unusable; 2: usage error.
func validate(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", "", "config file (default: MCPORTAL_CONFIG or /config/mcp.json)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *path == "" {
		settings, err := config.LoadSettings(getenv)
		if err != nil {
			fmt.Fprintln(stderr, "settings:", err)
			return 2
		}
		*path = settings.ConfigPath
	}
	cfg, err := config.Load(ctx, *path, os.LookupEnv)
	if err != nil {
		fmt.Fprintln(stderr, "config:", err)
		return 1
	}
	code := 0
	for _, name := range cfg.Names() {
		s := cfg.Servers[name]
		if s.Error != "" {
			fmt.Fprintf(stdout, "error   %s: %s\n", name, s.Error)
			code = 1
			continue
		}
		fmt.Fprintf(stdout, "ok      %s (%s)\n", name, s.Kind)
	}
	for _, w := range cfg.Warnings {
		fmt.Fprintf(stdout, "warning %s\n", w)
	}
	fmt.Fprintf(stdout, "%d servers, %d warnings\n", len(cfg.Servers), len(cfg.Warnings))
	return code
}
