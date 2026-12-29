package download

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// store is a downloader with its directory.
type store struct {
	*Downloader
	t   *testing.T
	dir string
}

func newStore(t *testing.T, s *hosts, change func(*Options)) *store {
	t.Helper()
	d := s.downloader(t, change)
	return &store{Downloader: d, t: t, dir: d.opts.Directories[0]}
}

func (s *store) path(name string) string { return filepath.Join(s.dir, name) }

func (s *store) write(name, content string) {
	s.t.Helper()
	if err := os.MkdirAll(filepath.Dir(s.path(name)), 0o755); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(s.path(name), []byte(content), 0o600); err != nil {
		s.t.Fatal(err)
	}
}

func (s *store) link(target, name string) {
	s.t.Helper()
	if err := os.Symlink(target, s.path(name)); err != nil {
		s.t.Fatal(err)
	}
}

// tree is every entry below the directory, files with their content.
func (s *store) tree() string {
	s.t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(s.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(s.dir, path)
		b.WriteString(rel + " " + d.Type().String())
		if d.Type().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			b.WriteString(" " + shaOf(data))
		}
		b.WriteString("\n")
		return nil
	})
	if err != nil {
		s.t.Fatal(err)
	}
	return b.String()
}

func sayData(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "data") }

const dataURL = "https://" + hostA + "/private/file?p=" + password

func TestGet(t *testing.T) {
	s := newStore(t, startHosts(t, sayData, nil), nil)
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	for _, r := range []Request{
		{Path: s.path("a.txt")},
		{Path: s.path("new/sub/b.txt"), SHA256: strings.ToUpper(shaOf([]byte("data"))), MaxBytes: 4},
		{Path: s.path("new//./sub/c.txt")},
		{Path: s.path("a.txt"), Overwrite: true},
	} {
		r.URL = dataURL
		got, err := s.Get(t.Context(), r)
		if want := (Result{filepath.Clean(r.Path), 4, shaOf([]byte("data"))}); err != nil || got != want {
			t.Fatalf("%s: %+v, %v", r.Path, got, err)
		}
		fi, err := os.Lstat(got.Path)
		if err != nil || fi.Mode() != 0o644 || fi.Size() != 4 {
			t.Errorf("%s: %v, %v", got.Path, fi.Mode(), err)
		}
	}
	if fi, err := os.Stat(s.path("new/sub")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("new directory: %v, %v", fi.Mode(), err)
	}
	if tree := s.tree(); strings.Contains(tree, ".part") {
		t.Errorf("left behind:\n%s", tree)
	}
}

// What is refused before the request: nothing is asked of any host.
func TestGetRefusesThePath(t *testing.T) {
	web := startHosts(t, sayData, nil)
	s := newStore(t, web, nil)
	outside := t.TempDir()
	s.write("file", "old")
	s.write("sub/file", "old")
	s.link(outside, "out")
	s.link("sub", "in")
	s.link("file", "link")
	s.link(filepath.Join(outside, "x"), "dangling")
	if err := syscall.Mkfifo(s.path("fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := s.tree()
	for path, want := range map[string]string{
		"":                               "absolute path",
		"file2":                          "absolute path",
		s.dir + "/../x":                  "absolute path",
		s.dir + "/a/../b":                "absolute path",
		s.dir + "/..":                    "absolute path",
		s.dir + "/a%2fb":                 "absolute path",
		s.dir + `/a\b`:                   "absolute path",
		s.dir + "/a\x00b":                "absolute path",
		s.dir:                            "below one of the allowed",
		s.dir + "/":                      "below one of the allowed",
		s.dir + "x/file":                 "below one of the allowed",
		filepath.Dir(s.dir) + "/file":    "below one of the allowed",
		"/etc/passwd":                    "below one of the allowed",
		s.path("out/file"):               "symbolic link",
		s.path("in/new"):                 "symbolic link",
		s.path("link"):                   "symbolic link",
		s.path("dangling"):               "symbolic link",
		s.path("dangling/new"):           "symbolic link",
		s.path("sub"):                    "not a regular file",
		s.path("fifo"):                   "not a regular file",
		s.path("file/new"):               "not a directory",
		s.path(strings.Repeat("a", 256)): "file name too long",
	} {
		_, err := s.Get(t.Context(), Request{URL: dataURL, Path: path, Overwrite: true})
		wantErr(t, err, want)
	}
	_, err := s.Get(t.Context(), Request{URL: dataURL, Path: s.path("file")})
	wantErr(t, err, "set overwrite to true")
	for want, r := range map[string]Request{
		"64 hex digits": {SHA256: "abc"}, "max_bytes must be from 1 to 1048576": {MaxBytes: 1<<20 + 1}, "from 1 to": {MaxBytes: -1},
		"not on the list": {URL: "https://evil.example/private/?p=" + password},
	} {
		if r.URL == "" {
			r.URL = dataURL
		}
		r.Path = s.path("new")
		_, err := s.Get(t.Context(), r)
		wantErr(t, err, want)
	}
	if after := s.tree(); after != before {
		t.Errorf("before:\n%s\nafter:\n%s", before, after)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("%d files outside", len(entries))
	}
	if n := len(web.requests()); n != 0 {
		t.Errorf("%d requests", n)
	}
}

// After every failure the old file is as it was and nothing else is there.
func TestFailuresLeaveNothing(t *testing.T) {
	web := startHosts(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/private/file" {
			sayData(w, r)
			return
		}
		failing(w, r)
	}, nil)
	check := func(t *testing.T, s *store, ctx context.Context, name, want string, r Request) {
		t.Helper()
		s.stall = 500 * time.Millisecond
		s.write("old", "old content")
		before := s.tree()
		r.URL = "https://" + hostA + "/private/" + name + "?p=" + password
		r.Path, r.Overwrite = s.path("old"), true
		got, err := s.Get(ctx, r)
		wantErr(t, err, want)
		if got != (Result{}) {
			t.Errorf("result %+v with an error", got)
		}
		if after := s.tree(); after != before {
			t.Errorf("before:\n%s\nafter:\n%s", before, after)
		}
	}
	for name, f := range failures {
		t.Run(name, func(t *testing.T) { check(t, newStore(t, web, nil), t.Context(), name, f.want, Request{}) })
	}
	t.Run("checksum", func(t *testing.T) {
		check(t, newStore(t, web, nil), t.Context(), "file", "not the one that was asked for", Request{SHA256: shaOf([]byte("other"))})
	})
	t.Run("max_bytes", func(t *testing.T) {
		check(t, newStore(t, web, nil), t.Context(), "file", "larger than 3 bytes", Request{MaxBytes: 3})
	})
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		check(t, newStore(t, web, nil), ctx, "stall", "cancelled", Request{})
	})
	t.Run("disk full", func(t *testing.T) {
		s := newStore(t, web, nil)
		s.wrap = func(w io.Writer) io.Writer { return &fullDisk{w: w, left: 2} }
		check(t, s, t.Context(), "file", "disk is full", Request{})
	})
	// The last moment: everything has arrived, then the bot gives up.
	t.Run("cancelled at the end", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := newStore(t, web, nil)
		p, err := newPartFile(target{s.path("old"), s.dir, []string{"old"}}, true)
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		wantErr(t, p.finish(ctx, "old", true), "cancelled")
		p.discard()
		if tree := s.tree(); tree != ". d---------\n" {
			t.Errorf("left behind:\n%s", tree)
		}
	})
}

// fullDisk takes left bytes and then has no space.
type fullDisk struct {
	w    io.Writer
	left int
}

func (f *fullDisk) Write(p []byte) (int, error) {
	n, _ := f.w.Write(p[:min(len(p), f.left)])
	f.left -= n
	if n < len(p) {
		return n, &fs.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC}
	}
	return n, nil
}

func TestFileErrors(t *testing.T) {
	for want, err := range map[string]error{
		"disk is full": syscall.EDQUOT, "no permission": syscall.EACCES, "read-only file system": syscall.EROFS, "could not be written": errors.New("x " + password),
	} {
		wantErr(t, fileError(&fs.PathError{Op: "open", Path: "/x", Err: err}), want)
	}
	s := newStore(t, startHosts(t, sayData, nil), func(o *Options) { o.Directories = []string{filepath.Join(o.Directories[0], "missing")} })
	_, err := s.Get(t.Context(), Request{URL: dataURL, Path: s.path("x")})
	wantErr(t, err, "missing does not exist")
}

// blocking is a host whose files arrive when the test says so.
func blocking(t *testing.T) (web *hosts, started <-chan struct{}, finish func()) {
	t.Helper()
	begin, end := make(chan struct{}, 10), make(chan struct{})
	web = startHosts(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "da")
		w.(http.Flusher).Flush()
		begin <- struct{}{}
		select {
		case <-end:
			_, _ = io.WriteString(w, "ta")
		case <-r.Context().Done():
		}
	}, nil)
	return web, begin, func() { close(end) }
}

// waitPart waits for the unfinished file of a download.
func (s *store) waitPart() string {
	s.t.Helper()
	for range 500 {
		if parts, _ := filepath.Glob(s.path(".mcportal-*.part")); len(parts) == 1 {
			return parts[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.t.Fatal("no part file")
	return ""
}

func TestTogether(t *testing.T) {
	web, started, finish := blocking(t)
	alias := filepath.Join(t.TempDir(), "alias")
	s := newStore(t, web, func(o *Options) { o.Directories = append(o.Directories, alias) })
	if err := os.Symlink(s.dir, alias); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	get := func(name string) {
		_, err := s.Get(t.Context(), Request{URL: dataURL, Path: s.path(name)})
		done <- err
	}
	go get("a")
	<-started
	// The unfinished file is only for its owner, and it is no file with the name.
	if fi, err := os.Stat(s.waitPart()); err != nil || fi.Mode() != 0o600 {
		t.Errorf("part file: %v, %v", fi.Mode(), err)
	}
	for _, p := range []string{s.path("a"), s.dir + "//a", alias + "/a"} {
		_, err := s.Get(t.Context(), Request{URL: dataURL, Path: p, Overwrite: true})
		wantErr(t, err, "another download to this path")
	}
	go get("b")
	<-started
	_, err := s.Get(t.Context(), Request{URL: dataURL, Path: s.path("c")})
	wantErr(t, err, "2 downloads are running already")
	finish()
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	for _, name := range []string{"c", "d"} {
		if _, err := s.Get(t.Context(), Request{URL: dataURL, Path: s.path(name)}); err != nil {
			t.Errorf("after the others: %v", err)
		}
	}
}

// Something else puts a file, or a link, at the path while the download runs.
func TestPathTakenMeanwhile(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	for name, c := range map[string]struct {
		put       func(*store)
		overwrite bool
		want      string
	}{
		"file": {func(s *store) { s.write("a", "foreign") }, false, "set overwrite to true"},
		"link": {func(s *store) { s.link(outside, "a") }, true, "symbolic link"},
	} {
		t.Run(name, func(t *testing.T) {
			web, started, finish := blocking(t)
			s := newStore(t, web, nil)
			done := make(chan error, 1)
			go func() {
				_, err := s.Get(t.Context(), Request{URL: dataURL, Path: s.path("a"), Overwrite: c.overwrite})
				done <- err
			}()
			<-started
			s.waitPart()
			c.put(s)
			finish()
			wantErr(t, <-done, c.want)
			if tree := s.tree(); strings.Contains(tree, ".part") || strings.Contains(tree, shaOf([]byte("data"))) {
				t.Errorf("tree:\n%s", tree)
			}
		})
	}
}

// The directory of the file is one that is open: a link that takes the place of
// a directory while the path is walked is not followed.
func TestDirectoryReplacedByLink(t *testing.T) {
	s := newStore(t, startHosts(t, sayData, nil), nil)
	s.write("sub/x", "x")
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	dir, err := target{s.path("sub/f"), s.dir, []string{"sub", "f"}}.openDir(false)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if err := errors.Join(os.Rename(s.path("sub"), s.path("moved")), os.Mkdir(s.path("other"), 0o755)); err != nil {
		t.Fatal(err)
	}
	before, err := root.Lstat("moved")
	if err != nil {
		t.Fatal(err)
	}
	s.link("other", "sub")
	if _, err := enter(root, "sub", before); !errors.Is(err, errLink) {
		t.Errorf("a link that took the place of the directory: %v", err)
	}
	if err := dir.WriteFile("f", []byte("y"), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(s.path("moved/f")); err != nil || !bytes.Equal(data, []byte("y")) {
		t.Errorf("moved/f = %q, %v", data, err)
	}
}

func FuzzDestPath(f *testing.F) {
	parent := f.TempDir()
	dir := filepath.Join(parent, "files")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		f.Fatal(err)
	}
	_ = os.Symlink(parent, filepath.Join(dir, "up"))
	d, err := New(Options{Hosts: testHosts, Directories: []string{dir}, MaxBytes: 1, Timeout: time.Second})
	if err != nil {
		f.Fatal(err)
	}
	for _, s := range []string{"/a", "/../a", "/sub/a", "/up/a", "//sub/./a", "/%2e%2e/a", `/..\a`, "x/a", ""} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, rest string) {
		if _, err := d.locate(rest); err == nil && !strings.HasPrefix(rest, dir+"/") && !strings.HasPrefix(filepath.Clean(rest), dir+"/") {
			t.Errorf("%q is accepted", rest)
		}
		tg, err := d.locate(dir + rest)
		if err != nil {
			return
		}
		if !strings.HasPrefix(tg.path, dir+"/") || filepath.Join(dir, filepath.Join(tg.parts...)) != tg.path {
			t.Fatalf("%q leads to %+v", rest, tg)
		}
		p, err := newPartFile(tg, false)
		if err != nil {
			return
		}
		defer p.discard()
		in, err := filepath.EvalSymlinks(p.file.Name())
		if err != nil || !strings.HasPrefix(in, dir+"/") {
			t.Errorf("%q: the file is %q, %v", rest, in, err)
		}
	})
}
