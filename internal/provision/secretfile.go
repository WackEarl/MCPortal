package provision

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// maxSecretBytes bounds a secret file. A password or token is far shorter;
// the limit keeps a wrong path (a log, a device) from being read whole.
const maxSecretBytes = 4096

// Errors of a secret file. They wrap the path (never the content), so that
// the message tells which file is wrong and why.
var (
	// ErrNotAbsolute means the path is relative.
	ErrNotAbsolute = errors.New("the path must be absolute")
	// ErrNotRegular means the path is a directory, a device or a pipe.
	ErrNotRegular = errors.New("not a regular file")
	// ErrTooLarge means the file is larger than a secret can be.
	ErrTooLarge = errors.New("file is too large for a secret")
	// ErrEmptySecret means the file has no content besides whitespace.
	ErrEmptySecret = errors.New("the file is empty")
	// ErrMultiLine means the file has more than one line.
	ErrMultiLine = errors.New("the file must hold one line")
)

// ReadSecretFile returns the content of the file at path without its
// trailing newline. It also returns a warning when other users can read the
// file (mode, owner and group only; the content is never part of it), or ""
// when the file is private enough. childUID and childGID are
// MCPORTAL_CHILD_UID/GID, nil when not set.
//
// The error never contains the content: it names the file and the problem.
func ReadSecretFile(path string, childUID, childGID *uint32) (secret, warning string, err error) {
	if !filepath.IsAbs(path) {
		return "", "", fmt.Errorf("%s: %w", path, ErrNotAbsolute)
	}
	// Stat before opening: opening a pipe would block.
	fi, err := os.Stat(path)
	if err != nil {
		return "", "", err
	}
	if !fi.Mode().IsRegular() {
		return "", "", fmt.Errorf("%s: %w", path, ErrNotRegular)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxSecretBytes+1))
	if err != nil {
		return "", "", err
	}
	if len(b) > maxSecretBytes {
		return "", "", fmt.Errorf("%s: %w (more than %d bytes)", path, ErrTooLarge, maxSecretBytes)
	}
	secret = strings.TrimRight(string(b), "\r\n")
	switch {
	case strings.TrimSpace(secret) == "":
		return "", "", fmt.Errorf("%s: %w", path, ErrEmptySecret)
	case strings.ContainsAny(secret, "\r\n"):
		return "", "", fmt.Errorf("%s: %w", path, ErrMultiLine)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		warning = permissionWarning(path, fi.Mode().Perm(), st.Uid, st.Gid, childUID, childGID)
	}
	return secret, warning, nil
}

// fixHint is appended to every permission warning.
const fixHint = "; use mode 0400 owned by root: chown root:root and chmod 400"

// permissionWarning is the warning for a secret file with the given mode,
// owner and group, or "". Group read for the group of root-owned files is
// normal; only the servers' own UID and GID and everybody else count: the
// stdio servers are third-party code and must not read the secrets.
func permissionWarning(path string, mode os.FileMode, owner, group uint32, childUID, childGID *uint32) string {
	switch {
	case mode&0o004 != 0:
		return fmt.Sprintf("secret file %s is readable by every user (mode %04o)%s", path, mode, fixHint)
	case childUID != nil && owner == *childUID && mode&0o400 != 0:
		return fmt.Sprintf("secret file %s belongs to the servers' UID %d (mode %04o): the stdio servers can read it%s", path, owner, mode, fixHint)
	case childGID != nil && group == *childGID && mode&0o040 != 0:
		return fmt.Sprintf("secret file %s is readable by the servers' GID %d (mode %04o): the stdio servers can read it%s", path, group, mode, fixHint)
	}
	return ""
}
