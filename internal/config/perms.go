package config

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// FilePermissionWarning checks who can read or change the config file and
// returns a warning, or "" when the file is private enough or cannot be
// checked (it does not exist, or the platform has no owner and group).
//
// mcp.json holds the headers, tokens and env values of every server. The
// stdio servers are third-party code: one that can read the file can read
// the secrets of all the others, and one that can change it can unlock
// itself, because the file is reloaded when it changes. Mode 0600, owned by
// root (or by MCPortal's user), keeps them out. childUID and childGID are
// MCPORTAL_CHILD_UID/GID, nil when not set.
func FilePermissionWarning(path string, childUID, childGID *uint32) string {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return filePermissionWarning(path, fi.Mode().Perm(), st.Uid, st.Gid, childUID, childGID)
}

// fixHint is appended to every permission warning.
const fixHint = "; use mode 0600 owned by root: chown root:root and chmod 600"

// filePermissionWarning is FilePermissionWarning for a file with the given
// mode, owner and group.
func filePermissionWarning(path string, mode fs.FileMode, owner, group uint32, childUID, childGID *uint32) string {
	switch {
	case mode&0o002 != 0:
		return fmt.Sprintf("config file %s is writable by every user (mode %04o): a stdio server could change it, and the file is reloaded when it changes%s", path, mode, fixHint)
	case childUID != nil && owner == *childUID && mode&0o200 != 0:
		return fmt.Sprintf("config file %s belongs to the servers' UID %d and is writable by it (mode %04o): a stdio server could change it, and the file is reloaded when it changes%s", path, owner, mode, fixHint)
	case childGID != nil && group == *childGID && mode&0o020 != 0:
		return fmt.Sprintf("config file %s is writable by the servers' GID %d (mode %04o): a stdio server could change it, and the file is reloaded when it changes%s", path, group, mode, fixHint)
	case mode&0o004 != 0:
		return fmt.Sprintf("config file %s is readable by every user (mode %04o): the stdio servers can read the headers, tokens and env values of all servers%s", path, mode, fixHint)
	case childUID != nil && owner == *childUID && mode&0o400 != 0:
		return fmt.Sprintf("config file %s belongs to the servers' UID %d (mode %04o): the stdio servers can read the headers, tokens and env values of all servers%s", path, owner, mode, fixHint)
	case childGID != nil && group == *childGID && mode&0o040 != 0:
		return fmt.Sprintf("config file %s is readable by the servers' GID %d (mode %04o): the stdio servers can read the headers, tokens and env values of all servers%s", path, group, mode, fixHint)
	}
	return ""
}
