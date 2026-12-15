package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// SeedMode says what EnsureDefault did.
type SeedMode string

const (
	// SeedNone: the file has content (or is not a regular file); nothing was written.
	SeedNone SeedMode = ""
	// SeedCreated: the file did not exist and was created.
	SeedCreated SeedMode = "created"
	// SeedFilled: the file was empty (no bytes, or only white space) and was replaced.
	SeedFilled SeedMode = "replaced empty file"
	// SeedFilledInPlace: the file was empty and could not be replaced (a
	// single file mounted into a container), so it was written in place.
	SeedFilledInPlace SeedMode = "filled empty file in place"
)

// maxBlankSize bounds how much of an existing file is read to see whether it
// is only white space: anything larger has content.
const maxBlankSize = 4096

// EnsureDefault writes content to path when there is no config file yet or
// the file is empty (no bytes, or only white space). A file with content is
// never touched, however broken it is: that is the operator's file.
//
// The file is written to a temporary file in the same directory (mode 0600,
// synced) and then put in place in one step, so a reader sees all of it or
// nothing; a missing file is never replaced by one that appeared in the
// meantime. A file that does not exist is created with mode 0600, matching
// FilePermissionWarning. An empty file is replaced the same way, which also
// sets mode 0600; when it cannot be replaced (a bind-mounted single file) its
// content is written in place and its mode stays as it is. The parent
// directory is not created. A symbolic link is followed, so that it stays a
// link.
//
// It returns SeedNone with a nil error when it left the file alone,
// including a path that is a directory or a link to nothing: loading the
// file then reports the problem as before. Any other failure (a read-only
// mount, a directory that is missing or not writable) is returned and leaves
// the file as it was.
func EnsureDefault(path string, content []byte) (SeedMode, error) {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		if err := createExclusive(path, content); err != nil {
			if errors.Is(err, fs.ErrExist) { // created by someone else in between
				return SeedNone, nil
			}
			return SeedNone, err
		}
		return SeedCreated, nil
	} else if err != nil {
		return SeedNone, err
	}
	fi, err := os.Stat(path) // follows a link
	if err != nil || !fi.Mode().IsRegular() {
		return SeedNone, nil // dangling link, directory, device: Load reports it
	}
	if fi.Size() > maxBlankSize {
		return SeedNone, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return SeedNone, err
	}
	if len(bytes.TrimSpace(data)) != 0 {
		return SeedNone, nil
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return SeedNone, err
	}
	tmp, err := writeTemp(filepath.Dir(target), content)
	if err == nil {
		err = os.Rename(tmp, target)
		if err != nil {
			_ = os.Remove(tmp)
		}
	}
	if err == nil {
		return SeedFilled, nil
	}
	// A file that is a mount point cannot be replaced; its content still can
	// be written.
	f, openErr := os.OpenFile(target, os.O_WRONLY|os.O_TRUNC, 0)
	if openErr != nil {
		return SeedNone, err
	}
	_, werr := f.Write(content)
	if serr := f.Sync(); werr == nil {
		werr = serr
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return SeedNone, werr
	}
	return SeedFilledInPlace, nil
}

// createExclusive creates path with content and mode 0600, failing with
// fs.ErrExist when path exists. The content is complete before the name
// appears: it is written to a temporary file and hard-linked (which never
// replaces). A file system without hard links gets a rename instead, after a
// last check.
func createExclusive(path string, content []byte) error {
	tmp, err := writeTemp(filepath.Dir(path), content)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp) }()
	err = os.Link(tmp, path)
	if err == nil || errors.Is(err, fs.ErrExist) {
		return err
	}
	if _, serr := os.Lstat(path); serr == nil {
		return fs.ErrExist
	}
	return os.Rename(tmp, path)
}

// writeTemp writes content to a new file with mode 0600 in dir and returns
// its name. The data is synced before the file is closed.
func writeTemp(dir string, content []byte) (string, error) {
	f, err := os.CreateTemp(dir, ".mcp.json.*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	fail := func(err error) (string, error) {
		_ = f.Close()
		_ = os.Remove(name)
		return "", fmt.Errorf("write %s: %w", name, err)
	}
	if err := f.Chmod(0o600); err != nil {
		return fail(err)
	}
	if _, err := f.Write(content); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", fmt.Errorf("write %s: %w", name, err)
	}
	return name, nil
}
