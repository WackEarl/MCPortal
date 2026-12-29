// Package files keeps the files that bots transfer over short-lived links: a
// bot uploads a file and names it in the arguments of a call, or downloads the
// binary data of an answer, so that no base64 goes through the model.
//
// The store holds one-time tokens (only their hash) and the files on disk.
// Everything is bound to one bot, limited in number and size and gone after a
// short time; nothing survives a restart.
package files

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/fileref"
)

// Limits of the transfers.
const (
	// TokenTTL is how long a token may be used, and how long a file waits for
	// its download.
	TokenTTL = 10 * time.Minute
	// UploadTTL is how long an uploaded file can be named in calls.
	UploadTTL = 60 * time.Minute
	// MaxUploads is the most uploaded files of a bot; the oldest one makes room.
	MaxUploads = 4
	// MaxOpenUploads is the most uploads of a bot that wait or run.
	MaxOpenUploads = 4
	// MaxDownloads is the most files of a bot that wait for their download, and
	// MaxDownloadFactor times the file limit their most bytes. Nothing makes
	// room: a link that was handed out stays good.
	MaxDownloads      = 32
	MaxDownloadFactor = 4
	// TotalFactor times the file limit is the most all files take together,
	// running uploads included.
	TotalFactor = 16

	sweepEvery   = time.Minute
	tokenPrefix  = "mcpf_"
	tokenLen     = len(tokenPrefix) + 43
	auditTimeout = 5 * time.Second
)

// Errors of the store. Unknown, expired and foreign are one error on purpose.
var (
	ErrUnknownFile    = errors.New("unknown file")
	ErrTooLarge       = errors.New("file is larger than the limit")
	ErrFull           = errors.New("the file store is full")
	ErrTooManyUploads = errors.New("too many open uploads")
	ErrTooManyFiles   = errors.New("too many files wait for their download")
)

// Events of the audit log.
const (
	EventUploaded   = "file_uploaded"
	EventSent       = "file_sent"
	EventLinked     = "file_linked"
	EventDownloaded = "file_downloaded"
)

// Event is one line for the audit log: never a token, never content.
type Event struct {
	Name, Bot, Server, Tool string
	SHA256                  string
	Size                    int64
}

// Options configure a Store.
type Options struct {
	// Dir is the directory of the files. It is created, and emptied by New.
	Dir string
	// MaxFile is the largest file in bytes.
	MaxFile int64
	// URL is where Handler is served, for the links.
	URL string
	// Clock and Logger may be nil.
	Clock  clock.Clock
	Logger *slog.Logger
	// Guard checks and limits the requests to Handler.
	Guard Guard
	// Active reports whether a bot may still use its tokens.
	Active func(ctx context.Context, bot string) (bool, error)
	// Audit writes an entry to the audit log; may be nil.
	Audit func(ctx context.Context, e Event) error
	// TransferTimeout bounds one upload or download (10 minutes if 0).
	TransferTimeout time.Duration
}

// Store keeps tokens and files. It is safe for concurrent use.
type Store struct {
	opts Options
	log  *slog.Logger
	root *os.Root

	mu     sync.Mutex
	tokens map[string]*token // by the hash of the token
	files  map[*file]struct{}
	bots   map[string]*usage
	used   int64 // bytes of all files and of what running uploads may still need
}

// usage is what one bot holds.
type usage struct {
	openUploads   int // tokens that wait and uploads that run
	downloads     int
	downloadBytes int64
}

type token struct {
	bot     string
	expires time.Time
	file    *file // what a download token is for; nil for an upload
}

// file is a stored file. Its bytes count until it is neither listed nor open:
// the disk space of a deleted file is free only then.
type file struct {
	bot      string
	ref      fileref.Ref
	name     string
	download bool
	added    time.Time
	expires  time.Time
	open     int
	listed   bool
}

// New returns a Store on an empty directory. A path that is a symbolic link or
// no directory is an error: what is in it would be deleted.
func New(opts Options) (*Store, error) {
	if opts.Clock == nil {
		opts.Clock = clock.Real()
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.TransferTimeout <= 0 {
		opts.TransferTimeout = 10 * time.Minute
	}
	if err := os.Mkdir(opts.Dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("file links: %w", err)
	}
	root, err := emptyDir(opts.Dir)
	if err != nil {
		return nil, fmt.Errorf("file links: %w", err)
	}
	return &Store{
		opts: opts, log: opts.Logger, root: root,
		tokens: map[string]*token{}, files: map[*file]struct{}{}, bots: map[string]*usage{},
	}, nil
}

// Clear empties the directory of a Store that is no longer used (the links were
// turned off). It does nothing if there is none.
func Clear(dir string) error {
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	root, err := emptyDir(dir)
	if err != nil {
		return err
	}
	return root.Close()
}

// emptyDir opens dir and deletes what is in it.
func emptyDir(dir string) (*os.Root, error) {
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%s must be a directory, not a symbolic link or a file", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*os.Root, error) {
		_ = root.Close()
		return nil, err
	}
	// The directory that was opened is the one that was looked at.
	if got, err := root.Stat("."); err != nil || !os.SameFile(fi, got) {
		return fail(fmt.Errorf("%s was replaced while it was opened", dir))
	}
	if err := root.Chmod(".", 0o700); err != nil {
		return fail(err)
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return fail(err)
	}
	for _, e := range entries {
		if err := root.RemoveAll(e.Name()); err != nil {
			return fail(err)
		}
	}
	return root, nil
}

// Dir is the directory of the files inside the data directory.
func Dir(dataDir string) string { return filepath.Join(dataDir, "transfers") }

// Run deletes what has expired, until ctx ends.
func (s *Store) Run(ctx context.Context) {
	t := s.opts.Clock.NewTimer(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C():
			s.mu.Lock()
			s.sweep()
			s.mu.Unlock()
			t.Reset(sweepEvery)
		}
	}
}

// MaxFile is the largest file in bytes.
func (s *Store) MaxFile() int64 { return s.opts.MaxFile }

// Ticket is what a bot needs for one transfer.
type Ticket struct {
	URL           string    `json:"url"`
	Method        string    `json:"method"`
	Authorization string    `json:"authorization"`
	ExpiresAt     time.Time `json:"expiresAt"`
	Curl          string    `json:"curl"`

	key string
}

// newTicket makes a token for t. s.mu is held.
func (s *Store) newTicket(t *token) Ticket {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails since Go 1.24
	secret := tokenPrefix + base64.RawURLEncoding.EncodeToString(b)
	key := hashToken(secret)
	s.tokens[key] = t
	tk := Ticket{URL: s.opts.URL, Method: "PUT", Authorization: "Bearer " + secret, ExpiresAt: t.expires.UTC(), key: key}
	what := "-T FILE"
	if t.file != nil {
		tk.Method, what = "GET", "-o FILE"
	}
	tk.Curl = fmt.Sprintf("curl -sS --fail-with-body %s -H 'Authorization: %s' '%s'", what, tk.Authorization, strings.ReplaceAll(s.opts.URL, "'", `'\''`))
	return tk
}

func hashToken(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return string(sum[:])
}

// bot returns the usage of a bot. s.mu is held.
func (s *Store) bot(name string) *usage {
	u := s.bots[name]
	if u == nil {
		u = &usage{}
		s.bots[name] = u
	}
	return u
}

// tidy forgets a bot that holds nothing. s.mu is held.
func (s *Store) tidy(name string) {
	if u := s.bots[name]; u != nil && *u == (usage{}) {
		delete(s.bots, name)
	}
}

// NewUpload hands out a token for one upload of bot.
func (s *Store) NewUpload(bot string) (Ticket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep()
	u := s.bot(bot)
	if u.openUploads >= MaxOpenUploads {
		return Ticket{}, ErrTooManyUploads
	}
	u.openUploads++
	return s.newTicket(&token{bot: bot, expires: s.opts.Clock.Now().Add(TokenTTL)}), nil
}

// NewDownload stores data for bot and hands out the token for its download.
func (s *Store) NewDownload(bot string, data []byte) (Ticket, fileref.Ref, error) {
	sum := sha256.Sum256(data)
	ref := fileref.Ref{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}
	if ref.Size > s.opts.MaxFile {
		return Ticket{}, ref, ErrTooLarge
	}
	s.mu.Lock()
	s.sweep()
	u := s.bot(bot)
	if u.downloads >= MaxDownloads || u.downloadBytes+ref.Size > MaxDownloadFactor*s.opts.MaxFile {
		s.tidy(bot)
		s.mu.Unlock()
		return Ticket{}, ref, ErrTooManyFiles
	}
	if !s.reserve(ref.Size) {
		s.tidy(bot)
		s.mu.Unlock()
		return Ticket{}, ref, ErrFull
	}
	u.downloads++
	u.downloadBytes += ref.Size
	s.mu.Unlock()

	name := newName()
	err := s.write(name, data)
	s.mu.Lock()
	defer s.mu.Unlock()
	f := &file{bot: bot, ref: ref, name: name, download: true}
	if err != nil {
		_ = s.root.Remove(name)
		s.free(f)
		s.log.Error("storing a file for download failed", "bot", bot, "error", err.Error())
		return Ticket{}, ref, ErrFull
	}
	f.added = s.opts.Clock.Now()
	f.expires = f.added.Add(TokenTTL)
	f.listed = true
	s.files[f] = struct{}{}
	return s.newTicket(&token{bot: bot, expires: f.expires, file: f}), ref, nil
}

// Revoke takes back a download that was not handed to the bot after all.
func (s *Store) Revoke(tk Ticket) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.tokens[tk.key]; t != nil && t.file != nil {
		delete(s.tokens, tk.key)
		s.unlist(t.file)
	}
}

// Handle is an uploaded file that stays readable until Close, also when it
// expires or has to make room meanwhile.
type Handle struct {
	*os.File
	Ref   fileref.Ref
	close func()
}

// Close ends the use of the file.
func (h *Handle) Close() error {
	err := h.File.Close()
	h.close()
	return err
}

// Open opens the file that bot uploaded. Unknown, expired and uploaded by
// another bot are the same error.
func (s *Store) Open(bot string, ref fileref.Ref) (*Handle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep()
	f := s.upload(bot, ref)
	if f == nil {
		return nil, ErrUnknownFile
	}
	return s.open(f)
}

// open opens f and counts the use. s.mu is held.
func (s *Store) open(f *file) (*Handle, error) {
	fd, err := s.root.Open(f.name)
	if err != nil {
		s.log.Error("opening a transferred file failed", "error", err.Error())
		return nil, ErrUnknownFile
	}
	f.open++
	return &Handle{File: fd, Ref: f.ref, close: sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		f.open--
		if f.open == 0 && !f.listed {
			s.free(f)
		}
	})}, nil
}

// upload finds an uploaded file of bot. s.mu is held.
func (s *Store) upload(bot string, ref fileref.Ref) *file {
	for f := range s.files {
		if !f.download && f.bot == bot && f.ref == ref {
			return f
		}
	}
	return nil
}

// reserve counts n bytes if they fit in. s.mu is held.
func (s *Store) reserve(n int64) bool {
	if s.used+n > TotalFactor*s.opts.MaxFile {
		return false
	}
	s.used += n
	return true
}

// free gives back what f counted for. s.mu is held.
func (s *Store) free(f *file) {
	s.used -= f.ref.Size
	if f.download {
		u := s.bot(f.bot)
		u.downloads--
		u.downloadBytes -= f.ref.Size
		s.tidy(f.bot)
	}
}

// unlist deletes f. Who has it open can go on reading. s.mu is held.
func (s *Store) unlist(f *file) {
	if !f.listed {
		return
	}
	f.listed = false
	delete(s.files, f)
	if err := s.root.Remove(f.name); err != nil {
		s.log.Error("deleting a transferred file failed", "error", err.Error())
	}
	if f.open == 0 {
		s.free(f)
	}
}

// sweep deletes what has expired. s.mu is held.
func (s *Store) sweep() {
	now := s.opts.Clock.Now()
	for key, t := range s.tokens {
		if !now.Before(t.expires) {
			delete(s.tokens, key)
			if t.file == nil {
				s.endUpload(t.bot)
			}
		}
	}
	for f := range s.files {
		if !now.Before(f.expires) {
			s.unlist(f)
		}
	}
}

// endUpload counts one open upload less. s.mu is held.
func (s *Store) endUpload(bot string) {
	s.bot(bot).openUploads--
	s.tidy(bot)
}

// keep lists an upload that has arrived in the file name. reserved is what was
// counted for it.
func (s *Store) keep(bot, name string, ref fileref.Ref, reserved int64) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep()
	s.used += ref.Size - reserved
	now := s.opts.Clock.Now()
	if old := s.upload(bot, ref); old != nil {
		s.unlist(old) // the same content again: only the time starts anew
	}
	var oldest *file
	n := 0
	for f := range s.files {
		if !f.download && f.bot == bot {
			n++
			if oldest == nil || f.added.Before(oldest.added) {
				oldest = f
			}
		}
	}
	if n >= MaxUploads {
		s.unlist(oldest)
	}
	f := &file{bot: bot, ref: ref, name: name, added: now, expires: now.Add(UploadTTL), listed: true}
	s.files[f] = struct{}{}
	return f.expires
}

// newName is a name for a file: random, nothing of it comes from a bot.
func newName() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails since Go 1.24
	return hex.EncodeToString(b)
}

func (s *Store) create(name string) (*os.File, error) {
	return s.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
}

func (s *Store) write(name string, data []byte) error {
	f, err := s.create(name)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

// Report writes e to the log and the audit log. A failed entry is logged and
// nothing more: the transfer has happened.
func (s *Store) Report(ctx context.Context, e Event) {
	s.log.Info("file transfer", "event", e.Name, "bot", e.Bot, "server", e.Server, "tool", e.Tool, "sha256", e.SHA256, "bytes", e.Size)
	if s.opts.Audit == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditTimeout)
	defer cancel()
	if err := s.opts.Audit(ctx, e); err != nil {
		s.log.Error("writing the audit log failed", "event", e.Name, "error", err.Error())
	}
}
