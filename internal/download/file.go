package download

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/WackEarl/mcportal/internal/argrules"
)

// Request is one download.
type Request struct {
	URL       string
	Path      string
	SHA256    string // checked if not empty
	MaxBytes  int64  // 0: the limit of the server
	Overwrite bool
}

// Result is a file that was loaded.
type Result struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

var sha256Hex = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// Get loads a file. Unless it succeeds, the file at the path stays as it was.
func (d *Downloader) Get(ctx context.Context, r Request) (Result, error) {
	select {
	case d.slots <- struct{}{}:
		defer func() { <-d.slots }()
	default:
		return Result{}, refuse("%d downloads are running already; try again later", maxRunning)
	}
	limit := d.opts.MaxBytes
	if r.MaxBytes != 0 {
		if r.MaxBytes < 0 || r.MaxBytes > limit {
			return Result{}, refuse("max_bytes must be from 1 to %d", limit)
		}
		limit = r.MaxBytes
	}
	if r.SHA256 != "" && !sha256Hex.MatchString(r.SHA256) {
		return Result{}, refuse("sha256 must be 64 hex digits")
	}
	if _, err := d.parseURL(r.URL); err != nil {
		return Result{}, err
	}
	t, err := d.locate(r.Path)
	if err != nil {
		return Result{}, err
	}
	release, ok := d.claim(t)
	if !ok {
		return Result{}, refuse("another download to this path is running")
	}
	defer release()
	// What can be known now is refused before anything is requested.
	dir, err := t.openDir(false)
	if err == nil {
		err = checkTarget(dir, t.name(), r.Overwrite)
		_ = dir.Close()
	}
	if err != nil && !errors.Is(err, errNoDir) {
		return Result{}, err
	}

	var p *partFile
	defer func() {
		if p != nil {
			p.discard()
		}
	}()
	got, err := d.fetch(ctx, r.URL, limit, func() (io.Writer, error) {
		var err error
		if p, err = newPartFile(t, r.Overwrite); err != nil {
			return nil, err
		}
		return d.wrap(p.file), nil
	})
	if err != nil {
		return Result{}, err
	}
	if r.SHA256 != "" && !strings.EqualFold(r.SHA256, got.sha256) {
		return Result{}, refuse("the file has the SHA-256 %s, not the one that was asked for", got.sha256)
	}
	if err := p.finish(ctx, t.name(), r.Overwrite); err != nil {
		return Result{}, err
	}
	return Result{Path: t.path, Size: got.size, SHA256: got.sha256}, nil
}

// target is where a file goes: the allowed directory and the parts of the path
// below it, the last one being the name of the file.
type target struct {
	path, root string
	parts      []string
}

func (t target) name() string { return t.parts[len(t.parts)-1] }

// locate finds the allowed directory that holds the path.
func (d *Downloader) locate(dest string) (target, error) {
	clean, ok := argrules.CleanPath(dest)
	if !ok || slices.Contains(strings.Split(dest, "/"), "..") {
		return target{}, refuse("dest_path must be an absolute path without \"..\", backslashes, control characters and percent-encoding")
	}
	root := ""
	for _, dir := range d.opts.Directories {
		// Of two that hold the path the inner one: the outer one may reach it only
		// over a link.
		if clean != dir && argrules.Under(clean, dir) && len(dir) > len(root) {
			root = dir
		}
	}
	if root == "" {
		return target{}, refuse("dest_path must be a file below one of the allowed directories: %s", strings.Join(d.opts.Directories, ", "))
	}
	return target{clean, root, strings.Split(strings.TrimPrefix(clean, root+"/"), "/")}, nil
}

// claim takes the path for one download at a time, also if two of the allowed
// directories are the same one.
func (d *Downloader) claim(t target) (release func(), ok bool) {
	key := t.path
	if resolved, err := filepath.EvalSymlinks(t.root); err == nil {
		key = path.Join(resolved, path.Join(t.parts...))
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.busy[key] {
		return nil, false
	}
	d.busy[key] = true
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.busy, key)
	}, true
}

var errNoDir = errors.New("no such directory")

// openDir opens the directory of the file. It goes there one part at a time and
// never through a symbolic link, also not one that takes the place of a
// directory meanwhile. Missing directories are made if create is set, but not
// the allowed directory itself: if that one is missing, a mount is.
func (t target) openDir(create bool) (*os.Root, error) {
	dir, err := os.OpenRoot(t.root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, refuse("the allowed directory %s does not exist", t.root)
	}
	if err != nil {
		return nil, fileError(err)
	}
	for _, part := range t.parts[:len(t.parts)-1] {
		next, err := step(dir, part, create)
		_ = dir.Close()
		if err != nil {
			return nil, err
		}
		dir = next
	}
	return dir, nil
}

func step(dir *os.Root, part string, create bool) (*os.Root, error) {
	fi, err := dir.Lstat(part)
	if errors.Is(err, fs.ErrNotExist) {
		if !create {
			return nil, errNoDir
		}
		if err = dir.Mkdir(part, 0o755); err == nil {
			err = dir.Chmod(part, 0o755) // whatever the umask is
		}
		if err == nil || errors.Is(err, fs.ErrExist) {
			fi, err = dir.Lstat(part)
		}
	}
	switch {
	case err != nil:
		return nil, fileError(err)
	case fi.Mode()&fs.ModeSymlink != 0:
		return nil, errLink
	case !fi.IsDir():
		return nil, refuse("a part of dest_path is not a directory")
	}
	return enter(dir, part, fi)
}

// enter opens the directory that fi describes, and nothing that has taken its
// place since.
func enter(dir *os.Root, part string, fi fs.FileInfo) (*os.Root, error) {
	next, err := dir.OpenRoot(part)
	if err != nil {
		return nil, fileError(err)
	}
	if opened, err := next.Stat("."); err != nil || !os.SameFile(fi, opened) {
		_ = next.Close()
		return nil, errLink
	}
	return next, nil
}

var errLink = refuse("dest_path leads over a symbolic link, which is not allowed")

// checkTarget refuses a path that must not be written to.
func checkTarget(dir *os.Root, name string, overwrite bool) error {
	fi, err := dir.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fileError(err)
	case fi.Mode()&fs.ModeSymlink != 0:
		return errLink
	case !fi.Mode().IsRegular():
		return refuse("dest_path exists and is not a regular file")
	case !overwrite:
		return refuse("dest_path exists; set overwrite to true to replace the file")
	}
	return nil
}

// partFile is the file while it is being loaded, next to its later place.
type partFile struct {
	dir  *os.Root
	file *os.File
	name string
}

func newPartFile(t target, overwrite bool) (*partFile, error) {
	dir, err := t.openDir(true)
	if err != nil {
		return nil, err
	}
	if err := checkTarget(dir, t.name(), overwrite); err != nil {
		_ = dir.Close()
		return nil, err
	}
	id := make([]byte, 16)
	_, _ = rand.Read(id) // never fails
	name := ".mcportal-" + hex.EncodeToString(id) + ".part"
	file, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = dir.Close()
		return nil, fileError(err)
	}
	return &partFile{dir, file, name}, nil
}

// finish gives the complete file its name.
func (p *partFile) finish(ctx context.Context, name string, overwrite bool) error {
	if err := errors.Join(p.file.Sync(), p.file.Chmod(0o644), p.file.Close()); err != nil {
		return fileError(err)
	}
	if err := checkTarget(p.dir, name, overwrite); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return refuse("the download was cancelled")
	}
	if err := p.dir.Rename(p.name, name); err != nil {
		return fileError(err)
	}
	p.name = ""
	return nil
}

// discard deletes the file unless finish has given it its name.
func (p *partFile) discard() {
	_ = p.file.Close()
	if p.name != "" {
		_ = p.dir.Remove(p.name)
	}
	_ = p.dir.Close()
}
