package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/provision"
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
	if extraArguments(stderr, fs.Args(), "usage: mcportal validate [--config FILE]   (use --config FILE to check another file)") {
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
	code := 0
	missing := missingProxies(cfg, settings)
	for _, name := range cfg.Names() {
		s := cfg.Servers[name]
		if s.Error != "" {
			fmt.Fprintf(stdout, "error   %s: %s\n", name, s.Error)
			code = 1
			continue
		}
		if why, ok := missing[name]; ok {
			fmt.Fprintf(stdout, "error   %s (%s): %s\n", name, s.Kind, why)
			code = 1
			continue
		}
		if s.PerBot {
			fmt.Fprintf(stdout, "ok      %s (%s, template)\n", name, s.Kind)
			continue
		}
		fmt.Fprintf(stdout, "ok      %s (%s)\n", name, s.Kind)
	}
	warnings, problems := provision.Check(provisionOptions(settings, cfg))
	for _, err := range problems {
		fmt.Fprintf(stdout, "error   provision %v\n", err)
		code = 1
	}
	warnings = append(slices.Clone(cfg.Warnings), warnings...)
	warnings = append(warnings, templateNotes(cfg)...)
	warnings = append(warnings, cfg.Access.Advice()...)
	if w := config.FilePermissionWarning(*path, settings.ChildUID, settings.ChildGID); w != "" {
		warnings = append(warnings, w)
	}
	for _, w := range warnings {
		fmt.Fprintf(stdout, "warning %s\n", w)
	}
	fmt.Fprintf(stdout, "%d servers, %d warnings\n", len(cfg.Servers), len(warnings))
	return code
}

// missingProxies names the servers that cannot work because the Docker
// socket proxy they need is not configured: a server of type docker needs
// MCPORTAL_DOCKER_SANDBOX_URL, a server with "wake" needs
// MCPORTAL_DOCKER_URL. Calls to them fail with config_error.
func missingProxies(cfg *config.Config, settings *config.Settings) map[string]string {
	out := map[string]string{}
	for name, s := range cfg.Servers {
		switch {
		case s.Error != "":
		case s.Kind == config.KindDocker && settings.DockerSandboxURL == "":
			out[name] = "MCPORTAL_DOCKER_SANDBOX_URL is not set; calls to it fail with config_error"
		case s.Wake != nil && settings.DockerURL == "":
			out[name] = "server has \"wake\" but MCPORTAL_DOCKER_URL is not set; calls to it fail with config_error"
		}
	}
	return out
}
