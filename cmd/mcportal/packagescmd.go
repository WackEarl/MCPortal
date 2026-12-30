package main

import (
	"context"
	"errors"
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
	"github.com/WackEarl/mcportal/internal/unlock"
)

const packagesUsage = `usage:
  mcportal packages install [--config FILE] [server...]  install the packages of the servers
  mcportal packages list [--config FILE]                 show which packages are installed
  mcportal packages prune [--config FILE] [--dry-run]    remove installs that no server uses
`

// newPackageManager returns the manager of the settings' packages directory.
func newPackageManager(ctx context.Context, log *slog.Logger, settings *config.Settings) *packages.Manager {
	return packages.New(ctx, packages.Options{
		Dir: settings.PackagesDir, LockPath: settings.PackagesLock, Logger: log,
		ChildUID: settings.ChildUID, ChildGID: settings.ChildGID,
		Python: defaultPython(),
	})
}

// packageUse is one package to install, with the servers that use it.
type packageUse struct {
	ref     packages.Ref // without Bin: it does not change what is installed
	servers []string
	bins    []binUse
}

// binUse is one value of "bin" of a package, with the servers that have it.
type binUse struct {
	bin     string
	servers []string
}

// packageRefs lists the packages of the served servers, each once. A name
// selects servers; no names selects all.
func packageRefs(cfg *config.Config, names []string) ([]*packageUse, error) {
	for _, n := range names {
		s, ok := cfg.Servers[n]
		switch {
		case !ok:
			return nil, fmt.Errorf("no server %q in the config", n)
		case s.Error != "":
			return nil, fmt.Errorf("server %q has a config error: %s", n, s.Error)
		case s.Package == nil:
			return nil, fmt.Errorf("server %q is not started from a package", n)
		}
	}
	var uses []*packageUse
	byRef := map[packages.Ref]*packageUse{}
	for _, name := range cfg.Names() {
		s := cfg.Servers[name]
		if s.Error != "" || s.Package == nil || (len(names) > 0 && !slices.Contains(names, name)) {
			continue
		}
		ref := *s.Package
		ref.Bin = ""
		// Without "python" and with the default one it is the same install.
		if ref.Ecosystem == packages.PyPI && ref.Python == "" {
			ref.Python = defaultPython()
		}
		u := byRef[ref]
		if u == nil {
			u = &packageUse{ref: ref}
			byRef[ref] = u
			uses = append(uses, u)
		}
		u.servers = append(u.servers, name)
		i := slices.IndexFunc(u.bins, func(b binUse) bool { return b.bin == s.Package.Bin })
		if i < 0 {
			i, u.bins = len(u.bins), append(u.bins, binUse{bin: s.Package.Bin})
		}
		u.bins[i].servers = append(u.bins[i].servers, name)
	}
	return uses, nil
}

// defaultPython is the interpreter of PyPI packages without "python".
func defaultPython() string {
	if v, _ := os.LookupEnv("UV_PYTHON"); v != "" {
		return v
	}
	return packages.DefaultPython
}

// installPackage installs a package once and checks the executable of every
// "bin". report is called once per bin with its servers, or once with all
// servers when the package cannot be installed: then there is no second try.
func installPackage(ctx context.Context, m packageEnsurer, u *packageUse, report func(servers string, entry packages.Entry, err error)) {
	for _, b := range u.bins {
		ref := u.ref
		ref.Bin = b.bin
		entry, err := m.Ensure(ctx, ref)
		if err != nil && !errors.Is(err, packages.ErrNoEntry) {
			report(strings.Join(u.servers, ", "), entry, err)
			return
		}
		report(strings.Join(b.servers, ", "), entry, err)
	}
}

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
	if sub != "install" && extraArguments(stderr, fs.Args(), packagesUsage) {
		return 2
	}
	settings, cfg, code := loadForPackages(ctx, *path, stderr, getenv)
	if code != 0 {
		return code
	}
	uses, err := packageRefs(cfg, fs.Args())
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
	for _, u := range uses {
		installPackage(ctx, m, u, func(servers string, entry packages.Entry, err error) {
			if err != nil {
				fmt.Fprintf(stdout, "error      %s (%s): %s\n", u.ref.Spec, servers, unlock.EscapeInvisible(err.Error()))
				code = 1
				return
			}
			fmt.Fprintf(stdout, "installed  %s (%s) -> %s\n", u.ref.Spec, servers, oneLine(entry.Command))
		})
	}
	if len(uses) == 0 {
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
	uses, err := packageRefs(cfg, fs.Args())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	m := newPackageManager(ctx, logging.New(stderr, slog.LevelInfo), settings)
	defer m.Close()
	code = 0
	newer := 0
	for _, u := range uses {
		ref := u.ref
		latest, err := m.Latest(ctx, ref)
		who := strings.Join(u.servers, ", ")
		if err != nil {
			fmt.Fprintf(stdout, "error    %s (%s): %s\n", ref.Spec, who, unlock.EscapeInvisible(err.Error()))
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
		nextUse := *u
		nextUse.ref.Spec = next
		installPackage(ctx, m, &nextUse, func(servers string, _ packages.Entry, err error) {
			if err != nil {
				fmt.Fprintf(stdout, "         install failed (%s): %s\n", servers, unlock.EscapeInvisible(err.Error()))
				code = 1
				return
			}
			fmt.Fprintf(stdout, "         installed next to %s (%s); the old version stays for going back\n", ref.Version, servers)
		})
	}
	switch {
	case len(uses) == 0:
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
	uses, err := packageRefs(cfg, nil)
	if err != nil {
		return // cannot happen without names
	}
	for _, u := range uses {
		if ctx.Err() != nil {
			return
		}
		installPackage(ctx, m, u, func(servers string, _ packages.Entry, err error) {
			if err != nil {
				log.Warn("installing a package failed; its servers try again at their first start",
					"package", u.ref.String(), "servers", servers, "error", err.Error())
			}
		})
	}
}
