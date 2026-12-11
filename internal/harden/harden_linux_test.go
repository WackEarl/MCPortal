//go:build linux

package harden

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
)

func setDumpable(t *testing.T, v uintptr) {
	t.Helper()
	if _, errno := prctl(prSetDumpable, v); errno != 0 {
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

// fakePrctl replaces the system call for the test and returns the calls it
// saw as {option, arg}.
func fakePrctl(t *testing.T, result uintptr, errno syscall.Errno) *[][2]uintptr {
	t.Helper()
	orig := prctl
	t.Cleanup(func() { prctl = orig })
	var calls [][2]uintptr
	prctl = func(option, arg uintptr) (uintptr, syscall.Errno) {
		calls = append(calls, [2]uintptr{option, arg})
		return result, errno
	}
	return &calls
}

func TestNoDumpAsksForNotDumpable(t *testing.T) {
	calls := fakePrctl(t, 0, 0)
	if err := NoDump(); err != nil {
		t.Fatalf("NoDump() error = %v", err)
	}
	if len(*calls) != 1 || (*calls)[0] != [2]uintptr{prSetDumpable, 0} {
		t.Errorf("NoDump() made the calls %v, want PR_SET_DUMPABLE 0 once", *calls)
	}
}

func TestNoDumpReportsTheFailure(t *testing.T) {
	fakePrctl(t, 0, syscall.EPERM)
	err := NoDump()
	if !errors.Is(err, syscall.EPERM) {
		t.Fatalf("NoDump() = %v, want an error wrapping EPERM", err)
	}
	if got := err.Error(); got != "prctl(PR_SET_DUMPABLE): operation not permitted" {
		t.Errorf("NoDump() error = %q, want it to name the call", got)
	}
}

func TestDumpable(t *testing.T) {
	fakePrctl(t, 1, 0)
	if got, err := dumpable(); err != nil || got != 1 {
		t.Errorf("dumpable() = %d, %v; want 1", got, err)
	}
	fakePrctl(t, 0, syscall.EINVAL)
	if _, err := dumpable(); !errors.Is(err, syscall.EINVAL) {
		t.Errorf("dumpable() error = %v, want it to wrap EINVAL", err)
	}
}
