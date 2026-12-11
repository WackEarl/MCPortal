//go:build linux

package harden

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
)

func setDumpable(t *testing.T, v uintptr) {
	t.Helper()
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetDumpable, v, 0); errno != 0 {
		t.Fatalf("prctl(PR_SET_DUMPABLE, %d) = %v", v, errno)
	}
}

// childReadsParentEnviron starts a child that tries to read this process's
// environment through /proc, as a stdio server under the same UID would.
func childReadsParentEnviron(t *testing.T) bool {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "cat", "/proc/"+strconv.Itoa(os.Getpid())+"/environ")
	return cmd.Run() == nil
}

func TestNoDumpBlocksSameUserFromReadingEnviron(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read it regardless")
	}
	t.Cleanup(func() { setDumpable(t, 1) })
	setDumpable(t, 1)
	// Control: without the hardening the read works, so the test below
	// proves the effect of NoDump and not of the environment.
	if !childReadsParentEnviron(t) {
		t.Skip("/proc/<pid>/environ is not readable here even when dumpable")
	}
	if err := NoDump(); err != nil {
		t.Fatalf("NoDump() error = %v", err)
	}
	if got, err := dumpable(); err != nil || got != 0 {
		t.Fatalf("dumpable = %d, %v; want 0", got, err)
	}
	if childReadsParentEnviron(t) {
		t.Error("a child under the same UID can still read /proc/<ppid>/environ")
	}
}

func TestNoDumpIsIdempotent(t *testing.T) {
	t.Cleanup(func() { setDumpable(t, 1) })
	for range 2 {
		if err := NoDump(); err != nil {
			t.Fatalf("NoDump() error = %v", err)
		}
	}
}
