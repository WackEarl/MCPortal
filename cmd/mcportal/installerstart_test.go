package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// probeNPM is an npm that tries to read the environment of the process that
// started it, records the outcome and fails.
const probeNPM = `#!/bin/sh
here=$(dirname "$0")
if cat "/proc/$PPID/environ" >/dev/null 2>&1; then r=readable; else r=denied; fi
echo "$r" >> "$here/probe.log"
exit 1
`

// TestInstallerStartIsHardened runs mcportal as its own process, without a
// child UID and without any stdio server, so that only the installer is
// started.
func TestInstallerStartIsHardened(t *testing.T) {
	if os.Geteuid() == 0 || runtime.GOOS != "linux" {
		t.Skip("the process hardening is tested on Linux as a non-root user")
	}
	for _, command := range []string{"serve", "packages install"} {
		t.Run(command, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "npm"), []byte(probeNPM), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("MCPORTAL_PACKAGES", filepath.Join(t.TempDir(), "packages"))
			t.Setenv("MCPORTAL_CHILD_UID", "")
			t.Setenv("MCPORTAL_CHILD_GID", "")
			cfg := writeConfig(t, `{"mcpServers": {"pkg": {"package": "npm:tool@1.0.0"}}}`)
			log := filepath.Join(dir, "probe.log")

			if command == "serve" {
				startServe(t, cfg)
			} else {
				cmd := exec.CommandContext(t.Context(), os.Args[0])
				cmd.Env = append(os.Environ(), "MCPORTAL_TEST_AS_MAIN=1",
					"MCPORTAL_TEST_ARGS=packages install", "MCPORTAL_CONFIG="+cfg)
				// The install fails, because this npm installs nothing.
				if out, err := cmd.CombinedOutput(); err == nil {
					t.Fatalf("packages install succeeded: %s", out)
				}
			}

			deadline := time.Now().Add(20 * time.Second)
			for {
				b, err := os.ReadFile(log)
				if err == nil && strings.HasSuffix(string(b), "\n") {
					if got := string(b); got != "denied\n" {
						t.Errorf("npm probe of /proc/<ppid>/environ = %q, want denied", got)
					}
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("npm did not run within 20 s: %v", err)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}
