package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/logging"
	"github.com/WackEarl/mcportal/internal/packages"
)

const packagesUsage = `usage:
  mcportal packages install [--config FILE] [server...]  install the packages of the servers
  mcportal packages list [--config FILE]                 show which packages are installed
  mcportal packages prune [--config FILE] [--dry-run]    remove installs that no server uses
`

// newPackageManager returns the manager of the settings' packages directory.
func newPackageManager(ctx context.Context, log *slog.Logger, settings *config.Settings) *packages.Manager {
	python, _ := os.LookupEnv("UV_PYTHON")
	return packages.New(ctx, packages.Options{
		Dir: settings.PackagesDir, LockPath: settings.PackagesLock, Logger: log,
		ChildUID: settings.ChildUID, ChildGID: settings.ChildGID,
		Python: python,
	})
}

// packageRefs lists the packages of the served servers, each once, with the
// servers that use it. A name selects servers; no names selects all.
func packageRefs(cfg *config.Config, names []string) (refs []packages.Ref, users map[string][]string, err error) {
	for _, n := range names {
		s, ok := cfg.Servers[n]
		switch {
		case !ok:
			return nil, nil, fmt.Errorf("no server %q in the config", n)
		case s.Error != "":
			return nil, nil, fmt.Errorf("server %q has a config error: %s", n, s.Error)
		case s.Package == nil:
			return nil, nil, fmt.Errorf("server %q is not started from a package", n)
		}
	}
	users = map[string][]string{}
	seen := map[packages.Ref]bool{}
	for _, name := range cfg.Names() {
		s := cfg.Servers[name]
		if s.Error != "" || s.Package == nil || (len(names) > 0 && !slices.Contains(names, name)) {
			continue
		}
		// The executable ("bin") does not change what is installed.
		ref := *s.Package
		ref.Bin = ""
		key := ref.String() + "|" + ref.Python
		users[key] = append(users[key], name)
		if !seen[ref] {
			seen[ref] = true
			refs = append(refs, *s.Package)
		}
	}
	return refs, users, nil
}

func refKey(r packages.Ref) string { return r.String() + "|" + r.Python }

// packagesCmd implements "mcportal packages install|list|prune".
func packagesCmd(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	var sub string
	var rest []string
	if len(args) > 0 {
		sub, rest = args[0], args[1:]
	}
	if sub != "install" && sub != "list" && sub != "prune" {
		fmt.Fprint(stderr, packagesUsage)
		return 2
	}
	fs := flag.NewFlagSet("packages "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", "", "config file (default: MCPORTAL_CONFIG or /config/mcp.json)")
	dryRun := false
	if sub == "prune" {
		fs.BoolVar(&dryRun, "dry-run", false, "only list what would be removed")
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if sub == "prune" && fs.NArg() > 0 {
		fmt.Fprint(stderr, packagesUsage)
		return 2
	}
	settings, cfg, code := loadForPackages(ctx, *path, stderr, getenv)
	if code != 0 {
		return code
	}
	refs, users, err := packageRefs(cfg, fs.Args())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	m := newPackageManager(ctx, logging.New(stderr, slog.LevelInfo), settings)
	defer m.Close()
	switch sub {
	case "list":
		return listPackages(m, cfg, stdout)
	case "prune":
		return prunePackages(ctx, m, cfg, dryRun, stdout, stderr)
	}
	code = 0
	for _, ref := range refs {
		entry, err := m.Ensure(ctx, ref)
		if err != nil {
			fmt.Fprintf(stdout, "error      %s: %v\n", ref.Spec, err)
			code = 1
			continue
		}
		fmt.Fprintf(stdout, "installed  %s (%s) -> %s\n", ref.Spec, strings.Join(users[refKey(ref)], ", "), entry.Command)
	}
	if len(refs) == 0 {
		fmt.Fprintln(stdout, "no server is started from a package")
	}
	return code
}

func loadForPackages(ctx context.Context, path string, stderr io.Writer, getenv func(string) string) (*config.Settings, *config.Config, int) {
	settings, err := config.LoadSettings(getenv)
	if err != nil {
		fmt.Fprintln(stderr, "settings:", err)
		return nil, nil, 2
	}
	if path == "" {
		path = settings.ConfigPath
	}
	cfg, err := config.Load(ctx, path, os.LookupEnv, settings.ParseOptions()...)
	if err != nil {
		fmt.Fprintln(stderr, "config:", err)
		return nil, nil, 1
	}
	return settings, cfg, 0
}

func listPackages(m *packages.Manager, cfg *config.Config, stdout io.Writer) int {
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SERVER\tPACKAGE\tSTATE")
	for _, name := range cfg.Names() {
		s := cfg.Servers[name]
		if s.Error != "" || s.Package == nil {
			continue
		}
		state := "not installed"
		if m.Installed(*s.Package) {
			state = "installed"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", name, s.Package.Spec, state)
	}
	if err := tw.Flush(); err != nil {
		return 1
	}
	return 0
}

func prunePackages(ctx context.Context, m *packages.Manager, cfg *config.Config, dryRun bool, stdout, stderr io.Writer) int {
	var keep []packages.Ref
	for _, s := range cfg.Servers {
		// Also of a server with a config error: a variable that is missing in
		// this environment must not cost the package.
		if s.Package != nil {
			keep = append(keep, *s.Package)
		}
	}
	removed, err := m.Prune(ctx, keep, dryRun)
	verb := "removed"
	if dryRun {
		verb = "would remove"
	}
	for _, p := range removed {
		fmt.Fprintf(stdout, "%s  %s\n", verb, p)
	}
	if err != nil {
		fmt.Fprintln(stderr, "prune:", err)
		return 1
	}
	if len(removed) == 0 {
		fmt.Fprintln(stdout, "nothing to remove")
	}
	return 0
}

// updateCmd implements "mcportal update [--install] [server...]": it shows
// which packages have a newer version and, with --install, installs the new
// version next to the current one. The config is the operator's: it is never
// changed. Switching is one edited line, and so is going back, because the
// old version stays installed until "mcportal packages prune".
func updateCmd(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", "", "config file (default: MCPORTAL_CONFIG or /config/mcp.json)")
	install := fs.Bool("install", false, "install the newer versions next to the current ones")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	settings, cfg, code := loadForPackages(ctx, *path, stderr, getenv)
	if code != 0 {
		return code
	}
	refs, users, err := packageRefs(cfg, fs.Args())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	m := newPackageManager(ctx, logging.New(stderr, slog.LevelInfo), settings)
	defer m.Close()
	code = 0
	newer := 0
	for _, ref := range refs {
		latest, err := m.Latest(ctx, ref.Spec)
		who := strings.Join(users[refKey(ref)], ", ")
		if err != nil {
			fmt.Fprintf(stdout, "error    %s (%s): %v\n", ref.Spec, who, err)
			code = 1
			continue
		}
		switch c := packages.CompareVersions(ref.Ecosystem, latest, ref.Version); {
		case c == 0:
			fmt.Fprintf(stdout, "current  %s (%s)\n", ref.Spec, who)
			continue
		case c < 0: // never offer to go back
			fmt.Fprintf(stdout, "current  %s (%s), newer than the registry's latest version %s\n", ref.Spec, who, latest)
			continue
		}
		newer++
		next := ref.WithVersion(latest)
		fmt.Fprintf(stdout, "update   %s -> %s (%s)\n", ref.Spec, latest, who)
		fmt.Fprintf(stdout, "         \"package\": %q\n", next.String())
		if !*install {
			continue
		}
		nextRef := ref
		nextRef.Spec = next
		if _, err := m.Ensure(ctx, nextRef); err != nil {
			fmt.Fprintf(stdout, "         install failed: %v\n", err)
			code = 1
			continue
		}
		fmt.Fprintf(stdout, "         installed next to %s; the old version stays for going back\n", ref.Version)
	}
	switch {
	case len(refs) == 0:
		fmt.Fprintln(stdout, "no server is started from a package")
	case newer > 0 && !*install:
		fmt.Fprintln(stdout, `change "package" in mcp.json to switch; "--install" installs the new versions first, so that the switch needs no download`)
	}
	return code
}

// packageEnsurer is what preinstall needs from the package manager.
type packageEnsurer interface {
	Ensure(ctx context.Context, ref packages.Ref) (packages.Entry, error)
}

// preinstall installs the packages of the served servers one after the other.
// A failure is logged and does not stop the others: the server's first start
// tries again and reports the error to the caller.
func preinstall(ctx context.Context, log *slog.Logger, m packageEnsurer, cfg *config.Config) {
	refs, users, err := packageRefs(cfg, nil)
	if err != nil {
		return // cannot happen without names
	}
	for _, ref := range refs {
		if ctx.Err() != nil {
			return
		}
		if _, err := m.Ensure(ctx, ref); err != nil {
			log.Warn("installing a package failed; its servers try again at their first start",
				"package", ref.String(), "servers", users[refKey(ref)], "error", err.Error())
		}
	}
}
