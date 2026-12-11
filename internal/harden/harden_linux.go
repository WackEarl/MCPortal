//go:build linux

package harden

import (
	"fmt"
	"syscall"
)

const (
	prSetDumpable = 4 // PR_SET_DUMPABLE
	prGetDumpable = 3 // PR_GET_DUMPABLE
)

// prctl is the system call; tests replace it to reach the error paths.
var prctl = func(option, arg uintptr) (uintptr, syscall.Errno) {
	r, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, option, arg, 0)
	return r, errno
}

func noDump() error {
	if _, errno := prctl(prSetDumpable, 0); errno != 0 {
		return fmt.Errorf("prctl(PR_SET_DUMPABLE): %w", errno)
	}
	return nil
}

// dumpable reports the current PR_GET_DUMPABLE value.
func dumpable() (int, error) {
	r, errno := prctl(prGetDumpable, 0)
	if errno != 0 {
		return 0, fmt.Errorf("prctl(PR_GET_DUMPABLE): %w", errno)
	}
	return int(r), nil
}
