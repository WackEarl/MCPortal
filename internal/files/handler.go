package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/fileref"
)

// Guard is what the handler needs from the authenticator of /hub: failed
// attempts count together with those of /hub, and so do the limits of a bot.
type Guard interface {
	// Reject counts a request with a bad token and returns the error to answer
	// it with.
	Reject(r *http.Request) error
	// Acquire applies the limits of a bot; release must be called if ok.
	Acquire(bot string) (release func(), ok bool)
	WriteError(w http.ResponseWriter, err error)
}

// errBadToken is every reason why a token is not good: the answer does not say
// which one it was.
var errBadToken = errors.New("bad file token")

// ServeHTTP takes an upload (PUT) and hands out a download (GET), each for a
// token that works once.
func (s *Store) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodPut && r.Method != http.MethodGet {
		wrongMethod(w, "GET, PUT")
		return
	}
	key, t, err := s.check(r)
	if err != nil {
		s.refuse(w, r, err)
		return
	}
	// The token is used up only when the transfer begins (begin), not by a
	// request that could not begin.
	want := http.MethodPut
	if t.file != nil {
		want = http.MethodGet
	}
	if r.Method != want {
		wrongMethod(w, want)
		return
	}
	release, ok := s.opts.Guard.Acquire(t.bot)
	if !ok {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	defer release()

	rc := http.NewResponseController(w)
	deadline := time.Now().Add(s.opts.TransferTimeout)
	// Not every writer has deadlines (a test recorder); the server's has. The
	// server sets the read deadline anew for the next request, the write
	// deadline it leaves alone.
	_ = rc.SetReadDeadline(deadline)
	_ = rc.SetWriteDeadline(deadline)
	defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
	if t.file != nil {
		s.sendDownload(w, r, key)
		return
	}
	s.takeUpload(w, r, key)
}

func wrongMethod(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
}

// check looks the token of r up without using it.
func (s *Store) check(r *http.Request) (key string, t *token, err error) {
	scheme, secret, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	secret = strings.TrimSpace(secret)
	if !ok || !strings.EqualFold(scheme, "Bearer") || len(secret) != tokenLen || !strings.HasPrefix(secret, tokenPrefix) {
		return "", nil, errBadToken
	}
	key = hashToken(secret)
	s.mu.Lock()
	s.sweep()
	t = s.tokens[key]
	s.mu.Unlock()
	if t == nil {
		return "", nil, errBadToken
	}
	active, err := s.opts.Active(r.Context(), t.bot)
	if err != nil {
		return "", nil, err
	}
	if !active {
		return "", nil, errBadToken
	}
	return key, t, nil
}

// refuse answers a request that check or begin turned down.
func (s *Store) refuse(w http.ResponseWriter, r *http.Request, err error) {
	if !errors.Is(err, errBadToken) {
		s.opts.Guard.WriteError(w, err)
		return
	}
	err = s.opts.Guard.Reject(r)
	if !errors.Is(err, auth.ErrInvalidToken) {
		s.opts.Guard.WriteError(w, err)
		return
	}
	w.Header().Set("WWW-Authenticate", `Bearer realm="mcportal"`)
	http.Error(w, "missing or invalid file token: it works once and for 10 minutes; get a new one", http.StatusUnauthorized)
}

// beginUpload uses the token up and reserves room, in one step: of parallel
// requests with one token exactly one gets here.
func (s *Store) beginUpload(key string, reserve int64) (bot string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep()
	t := s.tokens[key]
	if t == nil {
		return "", errBadToken
	}
	if !s.reserve(reserve) {
		return "", ErrFull
	}
	delete(s.tokens, key)
	return t.bot, nil
}

func (s *Store) takeUpload(w http.ResponseWriter, r *http.Request, key string) {
	reserved := r.ContentLength
	if reserved > s.opts.MaxFile {
		s.tooLarge(w)
		return
	}
	if reserved < 0 {
		reserved = s.opts.MaxFile // it says nothing about its size
	}
	bot, err := s.beginUpload(key, reserved)
	if errors.Is(err, ErrFull) {
		storeFull(w)
		return
	}
	if err != nil {
		s.refuse(w, r, err)
		return
	}
	kept := false
	name := newName()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.endUpload(bot)
		if !kept {
			_ = s.root.Remove(name)
			s.used -= reserved
		}
	}()
	ref, err := s.receive(name, http.MaxBytesReader(w, r.Body, s.opts.MaxFile))
	if err != nil {
		var we *writeError
		switch _, tooLarge := errors.AsType[*http.MaxBytesError](err); {
		case tooLarge:
			s.tooLarge(w)
		case errors.As(err, &we):
			s.log.Error("storing an upload failed", "bot", bot, "error", err.Error())
			storeFull(w)
		default:
			s.log.Info("upload ended early", "bot", bot)
			http.Error(w, "the upload ended early; get a new token and send the file again", http.StatusBadRequest)
		}
		return
	}
	expires := s.keep(bot, name, ref, reserved)
	kept = true
	s.Report(r.Context(), Event{Name: EventUploaded, Bot: bot, SHA256: ref.SHA256, Size: ref.Size})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"file": ref.String(), "expiresAt": expires.UTC()})
}

// writeError is a failure of the disk, in contrast to one of the client.
type writeError struct{ err error }

func (e *writeError) Error() string { return e.err.Error() }
func (e *writeError) Unwrap() error { return e.err }

type diskWriter struct{ w io.Writer }

func (d diskWriter) Write(p []byte) (int, error) {
	n, err := d.w.Write(p)
	if err != nil {
		err = &writeError{err}
	}
	return n, err
}

// receive writes body to the file name and returns what it holds.
func (s *Store) receive(name string, body io.Reader) (fileref.Ref, error) {
	f, err := s.create(name)
	if err != nil {
		return fileref.Ref{}, &writeError{err}
	}
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(diskWriter{f}, sum), body)
	if cerr := f.Close(); err == nil && cerr != nil {
		err = &writeError{cerr}
	}
	return fileref.Ref{SHA256: hex.EncodeToString(sum.Sum(nil)), Size: n}, err
}

func (s *Store) tooLarge(w http.ResponseWriter) {
	http.Error(w, "the file is larger than the limit of "+strconv.FormatInt(s.opts.MaxFile, 10)+" bytes", http.StatusRequestEntityTooLarge)
}

func storeFull(w http.ResponseWriter) {
	http.Error(w, "no room for the file; try again in a few minutes", http.StatusInsufficientStorage)
}

// beginDownload uses the token up and takes the file off the list: it is
// deleted, and only this request can still read it.
func (s *Store) beginDownload(key string) (h *Handle, bot string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep()
	t := s.tokens[key]
	if t == nil {
		return nil, "", errBadToken
	}
	delete(s.tokens, key)
	h, err = s.open(t.file)
	s.unlist(t.file)
	if err != nil {
		return nil, "", errBadToken
	}
	return h, t.bot, nil
}

func (s *Store) sendDownload(w http.ResponseWriter, r *http.Request, key string) {
	h, bot, err := s.beginDownload(key)
	if err != nil {
		s.refuse(w, r, err)
		return
	}
	defer h.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="mcportal-file"`)
	w.Header().Set("Content-Length", strconv.FormatInt(h.Ref.Size, 10))
	if _, err := io.Copy(w, h.File); err != nil {
		s.log.Info("download ended early", "bot", bot)
		return
	}
	s.Report(context.WithoutCancel(r.Context()), Event{Name: EventDownloaded, Bot: bot, SHA256: h.Ref.SHA256, Size: h.Ref.Size})
}
