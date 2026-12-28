package packages

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestInstallerStartNeedsAHardenedProcess(t *testing.T) {
	if os.Geteuid() == 0 || runtime.GOOS != "linux" {
		t.Skip("the process hardening is tested on Linux as a non-root user")
	}
	cause := errors.New("not available")
	orig := noDump
	t.Cleanup(func() { noDump = orig })
	noDump = func() error { return cause }

	ran := filepath.Join(t.TempDir(), "ran")
	_, err := execRunner{}.Run(t.Context(), Cmd{Name: "touch", Args: []string{ran}})
	if !errors.Is(err, cause) {
		t.Fatalf("Run() error = %v, want it to wrap the cause", err)
	}
	if !strings.Contains(err.Error(), "harden process before running touch: ") {
		t.Errorf("Run() error = %q, want it to name the command", err)
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the command ran although hardening failed (stat: %v)", err)
	}
}
