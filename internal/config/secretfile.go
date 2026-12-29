package config

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// Limits of ${file:...} references.
const (
	// DefaultSecretsDir is the directory the files of ${file:...} must be in
	// when MCPORTAL_SECRETS_DIR is not set.
	DefaultSecretsDir = "/secrets"
	// MaxSecretFileBytes is the largest secret file (before the trailing line
	// break is cut off).
	MaxSecretFileBytes = 64 << 10
	// maxSecretPath is the longest path a reference may name.
	maxSecretPath = 1024
)

// Kinds of failure of a secret file. They are what the watcher compares, so
// that a file that goes from "missing" to "too large" is a change as well.
const (
	failPath       = "path"
	failOutside    = "outside"
	failNotFound   = "not-found"
	failDenied     = "denied"
	failNotRegular = "not-regular"
	failTooLarge   = "too-large"
	failEmpty      = "empty"
	failNUL        = "nul"
	failUnreadable = "unreadable"
)

// FileSecretError reports a ${file:...} reference whose file cannot be used.
// It names the path (only when the path is a plain absolute path, otherwise
// not even that: a mistake must not echo what was typed) and the problem,
// never a byte of the content.
type FileSecretError struct {
	// Path is the path of the reference, empty if it was not a plain path.
	Path string
	// Reason says what is wrong.
	Reason string
	kind   string
}

func (e *FileSecretError) Error() string {
	if e.Path == "" {
		return "file secret: " + e.Reason
	}
	return fmt.Sprintf("file secret %q: %s", e.Path, e.Reason)
}

// errFileNotAllowed is returned for a ${file:...} reference in a field that
// does not take one. The callers add the name of the field.
var errFileNotAllowed = errors.New("a ${file:...} reference is not allowed in this field (allowed: env and headers of a server, secret and headers of an event receiver; command, args and url show in the process list and in logs)")

// errFileDefault is returned for ${file:path:-default}: a missing file must
// never turn into a silent default for a secret.
var errFileDefault = errors.New("a ${file:...} reference takes no default value")

// SecretFile is a file that a ${file:...} reference of the config named, in
// the state the config was parsed with. The watcher compares it with the
// file as it is now. It never holds content, only its hash.
type SecretFile struct {
	// Path is the path as written in the config.
	Path string
	// Sum is the SHA-256 of the value (the content without the trailing line
	// break); zero if the file could not be used.
	Sum [sha256.Size]byte
	// Failure is "" for a usable file, otherwise the kind of the problem
	// (missing, too large, ...).
	Failure string
}

func (f SecretFile) equal(o SecretFile) bool {
	return f.Path == o.Path && f.Sum == o.Sum && f.Failure == o.Failure
}

// secretOptions are what Parse knows beyond the file: the settings of the reader
// of the secret files and the directories that no download may go to.
type secretOptions struct {
	dir                string
	childUID, childGID *uint32
	// protected are absolute paths, see WithProtectedDirs.
	protected []string
	// afterResolve runs between the check of the symbolic links and the
	// opening of the file. Tests change the file there, to show that the
	// opening itself cannot leave the directory.
	afterResolve func()
}

// Option changes how a config is parsed.
type Option func(*secretOptions)

// WithSecretsDir sets the directory that ${file:...} paths must be in
// (MCPORTAL_SECRETS_DIR). Default DefaultSecretsDir.
func WithSecretsDir(dir string) Option {
	return func(o *secretOptions) { o.dir = dir }
}

// WithChildIDs sets MCPORTAL_CHILD_UID and MCPORTAL_CHILD_GID (nil if not
// set), for the permission warning of the secret files.
func WithChildIDs(uid, gid *uint32) Option {
	return func(o *secretOptions) { o.childUID, o.childGID = uid, gid }
}

func newSecretOptions(opts []Option) *secretOptions {
	o := &secretOptions{}
	for _, opt := range opts {
		opt(o)
	}
	if o.dir == "" {
		o.dir = DefaultSecretsDir
	}
	o.dir = filepath.Clean(o.dir)
	return o
}

// secretRead is the result of reading one secret file.
type secretRead struct {
	value string
	file  SecretFile
	err   *FileSecretError
	warn  string
}

// readSecret reads the file that a reference names. Nothing but the checks
// below decides whether a file is used:
//
//   - the path is absolute and clean (no "..", ".", "//") and below the
//     secrets directory;
//   - the symbolic links are resolved and the result is below the (resolved)
//     secrets directory; the file is then opened through os.Root, which
//     refuses to leave the directory again, so a link that is swapped in
//     after the check does not help either;
//   - the file is regular (a FIFO or a device is never read: it is opened
//     without blocking and looked at before the first read), at most
//     MaxSecretFileBytes (at most that much is read, so a file that grows
//     is no problem either), and not empty;
//   - only the trailing line break is cut off; a NUL byte is refused.
func readSecret(o *secretOptions, path string) secretRead {
	if err := checkSecretPath(o.dir, path); err != nil {
		return secretRead{err: err}
	}
	res := secretRead{file: SecretFile{Path: path}}
	fail := func(kind, reason string) secretRead {
		res.err = &FileSecretError{Path: path, Reason: reason, kind: kind}
		res.file.Failure = kind
		res.value = ""
		return res
	}

	realDir, err := filepath.EvalSymlinks(o.dir)
	if err != nil {
		return fail(failUnreadable, "the secrets directory "+o.dir+" cannot be read")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return failOpen(fail, err)
	}
	rel, ok := cutDir(resolved, realDir)
	if !ok {
		return fail(failOutside, "the file is outside the secrets directory (a symbolic link leaves it)")
	}
	if o.afterResolve != nil {
		o.afterResolve()
	}
	root, err := os.OpenRoot(realDir)
	if err != nil {
		return fail(failUnreadable, "the secrets directory "+o.dir+" cannot be read")
	}
	defer root.Close()
	// O_NONBLOCK: opening a FIFO must not wait for a writer.
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return failOpen(fail, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return fail(failUnreadable, "the file cannot be read")
	}
	if !fi.Mode().IsRegular() {
		return fail(failNotRegular, "the file is not a regular file")
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		res.warn = secretPermissionWarning(path, fi.Mode().Perm(), st.Uid, st.Gid, o.childUID, o.childGID)
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxSecretFileBytes+1))
	if err != nil {
		return fail(failUnreadable, "the file cannot be read")
	}
	if len(data) > MaxSecretFileBytes {
		return fail(failTooLarge, fmt.Sprintf("the file is larger than %d KiB", MaxSecretFileBytes>>10))
	}
	data = bytes.TrimRight(data, "\r\n")
	switch {
	case len(data) == 0:
		return fail(failEmpty, "the file is empty")
	case bytes.IndexByte(data, 0) >= 0:
		return fail(failNUL, "the file contains a NUL byte")
	}
	res.value = string(data)
	res.file.Sum = sha256.Sum256(data)
	return res
}

// failOpen turns the error of resolving or opening a file into a failure.
// The error text of the system is not used: it can contain a path.
func failOpen(fail func(kind, reason string) secretRead, err error) secretRead {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fail(failNotFound, "the file does not exist")
	case errors.Is(err, fs.ErrPermission):
		return fail(failDenied, "MCPortal may not read the file")
	case strings.Contains(err.Error(), "path escapes from parent"):
		// The check of the links passed: one was changed since.
		return fail(failOutside, "a symbolic link was changed while the file was opened and now leaves the secrets directory")
	default:
		return fail(failUnreadable, "the file cannot be opened")
	}
}

// cutDir returns p below dir (without the leading slash); ok is false if p is
// dir itself or not below it ("dir/" is not a clean path and never gets here).
func cutDir(p, dir string) (string, bool) {
	return strings.CutPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// checkSecretPath checks the path of a reference without touching the file
// system. The path is echoed in an error only after it passed the checks of
// its form: a secret that was typed in place of a path must not come back.
func checkSecretPath(dir, path string) *FileSecretError {
	bad := func(reason string) *FileSecretError { return &FileSecretError{Reason: reason, kind: failPath} }
	switch {
	case path == "" || len(path) > maxSecretPath || !plainPath(path):
		return bad("the path must be absolute and use only letters, digits and . _ - / + @ = , : (at most 1024 characters)")
	case !filepath.IsAbs(path) || filepath.Clean(path) != path:
		return bad("the path must be absolute and clean (no \"..\", \".\", repeated or trailing slash)")
	}
	if _, ok := cutDir(path, dir); !ok {
		return &FileSecretError{Path: path, Reason: "the path must be below the secrets directory " + dir, kind: failPath}
	}
	return nil
}

func plainPath(s string) bool {
	for i := range len(s) {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("._-/+@=,:", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// secretPermissionWarning says who besides MCPortal can read or change a
// secret file, or returns "". The stdio servers are third-party code: one
// that can read the file gets the secret of another server, one that can
// change it can put its own value into the file the next reload reads. Like
// the config file this is a warning, not a refusal: container secrets are
// 0444 unless the operator says otherwise.
func secretPermissionWarning(path string, mode fs.FileMode, owner, group uint32, childUID, childGID *uint32) string {
	switch {
	case mode&0o002 != 0:
		return fmt.Sprintf("secret file %s is writable by every user (mode %04o): a stdio server could replace the secret%s", path, mode, fixHint)
	case childUID != nil && owner == *childUID && mode&0o200 != 0:
		return fmt.Sprintf("secret file %s belongs to the servers' UID %d and is writable by it (mode %04o): a stdio server could replace the secret%s", path, owner, mode, fixHint)
	case childGID != nil && group == *childGID && mode&0o020 != 0:
		return fmt.Sprintf("secret file %s is writable by the servers' GID %d (mode %04o): a stdio server could replace the secret%s", path, group, mode, fixHint)
	case mode&0o004 != 0:
		return fmt.Sprintf("secret file %s is readable by every user (mode %04o): the stdio servers can read it%s", path, mode, fixHint)
	case childUID != nil && owner == *childUID && mode&0o400 != 0:
		return fmt.Sprintf("secret file %s belongs to the servers' UID %d (mode %04o): the stdio servers can read it%s", path, owner, mode, fixHint)
	case childGID != nil && group == *childGID && mode&0o040 != 0:
		return fmt.Sprintf("secret file %s is readable by the servers' GID %d (mode %04o): the stdio servers can read it%s", path, group, mode, fixHint)
	}
	return ""
}

// secretReader reads the files of one parse: every file once, so that two
// references to a file see the same value, and it remembers what it read.
type secretReader struct {
	o    *secretOptions
	seen map[string]secretRead
}

func newSecretReader(o *secretOptions) *secretReader {
	return &secretReader{o: o, seen: map[string]secretRead{}}
}

// value returns the value of the file at path.
func (r *secretReader) value(path string) (string, error) {
	res, ok := r.seen[path]
	if !ok {
		res = readSecret(r.o, path)
		r.seen[path] = res
	}
	if res.err != nil {
		return "", res.err
	}
	return res.value, nil
}

// files lists the files that were read (also the ones that failed, so that a
// file that appears later is noticed), sorted by path. A path that was not
// even a plain path below the directory is not in it: nothing but a change
// of the config can fix it.
func (r *secretReader) files() []SecretFile {
	var out []SecretFile
	for _, res := range r.seen {
		if res.file.Path != "" {
			out = append(out, res.file)
		}
	}
	slices.SortFunc(out, func(a, b SecretFile) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// warnings returns the permission warnings of the files that were read.
func (r *secretReader) warnings() []string {
	var out []string
	for _, res := range r.seen {
		if res.warn != "" {
			out = append(out, res.warn)
		}
	}
	slices.Sort(out)
	return out
}

// probeSecrets reads the files again, the way a parse would, and returns
// their state and whether it differs from the state in want.
func probeSecrets(o *secretOptions, want []SecretFile) ([]SecretFile, bool) {
	got := make([]SecretFile, len(want))
	changed := false
	for i, w := range want {
		got[i] = readSecret(o, w.Path).file
		if !got[i].equal(w) {
			changed = true
		}
	}
	return got, changed
}
