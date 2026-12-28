package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/packages"
)

func runMain(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(t.Context(), args, strings.NewReader(""), &out, &errOut, os.Getenv)
	t.Logf("mcportal %s = %d\n%s%s", args[0], code, out.String(), errOut.String())
	return code, out.String()
}

func serversConfig(t *testing.T, servers string) string {
	t.Helper()
	return writeConfig(t, `{"mcpServers":{`+servers+`}}`)
}

func TestUpdateNeverOffersAnOlderVersion(t *testing.T) {
	e := useFakeNPM(t) // the registry's latest version is 2.0.0
	cfg := serversConfig(t, `"a":{"package":"npm:tool@3.0.0-rc.1"}`)
	for _, args := range [][]string{{"update", "--config", cfg}, {"update", "--install", "--config", cfg}} {
		code, out := runMain(t, args...)
		if want := "current  npm:tool@3.0.0-rc.1 (a), newer than the registry's latest version 2.0.0\n"; code != 0 || out != want {
			t.Errorf("%v = %d, %q; want %q", args, code, out, want)
		}
	}
	if calls := e.npmCalls(t); slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, "install") }) {
		t.Errorf("npm calls = %q, want no install", calls)
	}
}

func TestUpdateSameVersionIsCurrent(t *testing.T) {
	useFakeNPM(t)
	code, out := runMain(t, "update", "--config", serversConfig(t, `"a":{"package":"npm:tool@2.0.0"}`))
	if want := "current  npm:tool@2.0.0 (a)\n"; code != 0 || out != want {
		t.Errorf("update = %d, %q; want %q", code, out, want)
	}
}

func TestPackagesInstallChecksEveryBin(t *testing.T) {
	e := useFakeNPM(t)
	cfg := serversConfig(t, `"a":{"package":"npm:tool@1.0.0"},"b":{"package":"npm:tool@1.0.0","bin":"nope"}`)
	code, out := runMain(t, "packages", "install", "--config", cfg)
	if code != 1 || !strings.Contains(out, "installed  npm:tool@1.0.0 (a)") || !strings.Contains(out, "error      npm:tool@1.0.0 (b): ") {
		t.Errorf("packages install = %d, %q; want a installed and b in error", code, out)
	}
	if calls := e.npmCalls(t); len(calls) != 1 {
		t.Errorf("npm calls = %q, want one install", calls)
	}
}

func TestPackagesFailedInstallIsNotRepeatedPerBin(t *testing.T) {
	e := useFakeNPM(t)
	cfg := serversConfig(t, `"a":{"package":"npm:broken@1.0.0","bin":"x"},"b":{"package":"npm:broken@1.0.0","bin":"y"}`)
	code, out := runMain(t, "packages", "install", "--config", cfg)
	if code != 1 || strings.Count(out, "error      ") != 1 || !strings.Contains(out, "error      npm:broken@1.0.0 (a, b): ") {
		t.Errorf("packages install = %d, %q; want one line for both servers", code, out)
	}
	if calls := e.npmCalls(t); len(calls) != 1 {
		t.Errorf("npm calls = %q, want one try", calls)
	}
}

func TestUpdateInstallChecksEveryBin(t *testing.T) {
	useFakeNPM(t)
	cfg := serversConfig(t, `"a":{"package":"npm:tool@1.0.0"},"b":{"package":"npm:tool@1.0.0","bin":"nope"}`)
	code, out := runMain(t, "update", "--install", "--config", cfg)
	if code != 1 || !strings.Contains(out, "installed next to 1.0.0 (a)") || !strings.Contains(out, "install failed (b): ") {
		t.Errorf("update --install = %d, %q; want a installed and b in error", code, out)
	}
}

type fakeEnsurer struct {
	calls []packages.Ref
	fail  func(packages.Ref) error
}

func (f *fakeEnsurer) Ensure(_ context.Context, ref packages.Ref) (packages.Entry, error) {
	f.calls = append(f.calls, ref)
	return packages.Entry{}, f.fail(ref)
}

func TestPreinstallNamesOnlyTheAffectedServers(t *testing.T) {
	cfg, err := config.Parse([]byte(`{"mcpServers":{
		"a":{"package":"pypi:tool==1.0"},
		"b":{"package":"pypi:tool==1.0","python":"3.12","bin":"nope"},
		"c":{"package":"npm:broken@1.0.0","bin":"x"},
		"d":{"package":"npm:broken@1.0.0","bin":"y"}}}`), os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("UV_PYTHON", "")
	m := &fakeEnsurer{fail: func(r packages.Ref) error {
		switch {
		case r.Name == "broken":
			return packages.ErrInstall
		case r.Bin == "nope":
			return fmt.Errorf("%w: nope", packages.ErrNoEntry)
		}
		return nil
	}}
	var log bytes.Buffer
	preinstall(t.Context(), slog.New(slog.NewTextHandler(&log, nil)), m, cfg)
	var got []string
	for _, r := range m.calls {
		got = append(got, r.Name+"/"+r.Bin)
	}
	if want := []string{"tool/", "tool/nope", "broken/x"}; !slices.Equal(got, want) {
		t.Errorf("Ensure calls = %q, want %q", got, want)
	}
	if n := strings.Count(log.String(), "installing a package failed"); n != 2 || !strings.Contains(log.String(), "servers=b ") || !strings.Contains(log.String(), `servers="c, d"`) {
		t.Errorf("log = %q; want a warning for b and one for c, d", log.String())
	}
}

func TestPackagesPruneKeepsThePackageOfABrokenServer(t *testing.T) {
	for name, broken := range map[string]string{
		"missing variable": `"env":{"X":"${MCPORTAL_TEST_UNSET}"}`,
		"idleMinutes":      `"idleMinutes":0`,
	} {
		t.Run(name, func(t *testing.T) {
			e := useFakeNPM(t)
			if code, _ := runMain(t, "packages", "install", "--config", serversConfig(t, `"a":{"package":"npm:tool@1.0.0"}`)); code != 0 {
				t.Fatal("install failed")
			}
			code, out := runMain(t, "packages", "prune", "--config", serversConfig(t, `"a":{"package":"npm:tool@1.0.0",`+broken+`}`))
			if code != 0 || out != "nothing to remove\n" {
				t.Errorf("packages prune = %d, %q; want nothing removed", code, out)
			}
			if _, err := os.Stat(filepath.Join(e.packages, "npm", "tool@1.0.0")); err != nil {
				t.Errorf("the package is gone: %v", err)
			}
		})
	}
}
