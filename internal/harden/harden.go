// Package harden holds process-level protections of MCPortal itself.
package harden

// NoDump makes the calling process non-dumpable (PR_SET_DUMPABLE 0). On
// Linux this makes /proc/<pid>/environ, /proc/<pid>/mem and the other
// per-process files root-owned and denies ptrace for processes of the same
// user. Without it a stdio child that runs under MCPortal's own UID (no
// MCPORTAL_CHILD_UID) could read the parent's environment, which holds the
// secrets used for ${VAR} substitution. It is a no-op on other platforms.
//
// The setting is not inherited by children: exec resets it for them.
func NoDump() error { return noDump() }
