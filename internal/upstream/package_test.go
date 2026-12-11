package upstream

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/packages"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// fakeInstaller answers Ensure with a fixed entry, after an optional wait.
type fakeInstaller struct {
	entry packages.Entry
	err   error
	block bool
	refs  []packages.Ref
}

func (f *fakeInstaller) Ensure(ctx context.Context, ref packages.Ref) (packages.Entry, error) {
	f.refs = append(f.refs, ref)
	if f.block {
		<-ctx.Done()
		return packages.Entry{}, ctx.Err()
	}
	return f.entry, f.err
}

func packageServer() *config.Server {
	return &config.Server{
		Name: "pkg", Kind: config.KindStdio,
		Package: &packages.Ref{Ecosystem: packages.NPM, Name: "tool", Version: "1.0.0"},
		Env:     fakemcp.StdioEnv(),
	}
}

func TestPackageServerStartsTheInstalledExecutable(t *testing.T) {
	cmd, args := fakemcp.StdioCommand()
	inst := &fakeInstaller{entry: packages.Entry{Command: cmd, Args: args}}
	s := connect(t.Context(), t, packageServer(), Options{Packages: inst})
	res, err := s.Call(t.Context(), "echo", map[string]any{"text": "from a package"}, time.Minute)
	if err != nil {
		t.Fatalf("Call(echo) error = %v", err)
	}
	if got := resultText(t, res); got != "from a package" {
		t.Errorf("Call(echo) = %q, want the answer of the started executable", got)
	}
	if len(inst.refs) != 1 || inst.refs[0].Name != "tool" {
		t.Errorf("Ensure was called with %+v, want once for the server's package", inst.refs)
	}
}

func TestPackageServerArgsFollowTheEntryArgs(t *testing.T) {
	inst := &fakeInstaller{entry: packages.Entry{Command: "node", Args: []string{"/packages/x/index.js"}}}
	srv := packageServer()
	srv.Args = []string{"--flag", "value"}
	got, err := NewConnector(Options{Packages: inst}).fromPackage(t.Context(), srv, time.Second)
	if err != nil {
		t.Fatalf("fromPackage error = %v", err)
	}
	if got.Command != "node" || !slices.Equal(got.Args, []string{"/packages/x/index.js", "--flag", "value"}) {
		t.Errorf("fromPackage = %q %v, want the entry first and the server's args after it", got.Command, got.Args)
	}
	if srv.Command != "" || !slices.Equal(srv.Args, []string{"--flag", "value"}) {
		t.Errorf("the configured server was changed: %q %v", srv.Command, srv.Args)
	}
}

func TestPackageServerWithoutInstaller(t *testing.T) {
	_, err := NewConnector(Options{}).Connect(t.Context(), packageServer(), time.Second)
	if !errors.Is(err, ErrNoPackages) {
		t.Errorf("Connect without a package manager error = %v, want ErrNoPackages", err)
	}
}

func TestPackageServerReportsAnInstallFailure(t *testing.T) {
	inst := &fakeInstaller{err: packages.ErrInstall}
	_, err := NewConnector(Options{Packages: inst}).Connect(t.Context(), packageServer(), time.Second)
	if !errors.Is(err, packages.ErrInstall) || !strings.Contains(err.Error(), "pkg") {
		t.Errorf("Connect error = %v, want ErrInstall naming the server", err)
	}
}

// An install longer than the start budget ends the start with a clear error;
// the install itself is not the connector's to cancel.
func TestPackageServerInstallBeyondTheStartBudget(t *testing.T) {
	inst := &fakeInstaller{block: true}
	start := time.Now()
	_, err := NewConnector(Options{Packages: inst}).Connect(t.Context(), packageServer(), 50*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "still being installed") {
		t.Errorf("Connect error = %v, want a deadline error saying the install is still running", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("Connect took %v, want it bounded by the budget", time.Since(start))
	}
}
