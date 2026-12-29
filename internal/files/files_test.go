package files

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/fileref"
	"github.com/WackEarl/mcportal/internal/store"
)

const testMax = 1000

type env struct {
	t      *testing.T
	s      *Store
	clk    *clock.Fake
	db     *store.Store
	auth   *auth.Authenticator
	dir    string
	ts     *httptest.Server
	mu     sync.Mutex
	events []Event
	logs   *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// newEnv is a store with the authenticator of /hub, both on one fake clock, and
// the bots alpha and beta. The authenticator allows one request at a time.
func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, clk: clock.NewFake(time.Unix(1_800_000_000, 0)), dir: filepath.Join(t.TempDir(), "transfers"), logs: &syncBuffer{}}
	var err error
	if e.db, err = store.Open(t.Context(), t.TempDir(), e.clk); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.db.Close() })
	for _, bot := range []string{"alpha", "beta"} {
		_, hash, prefix := auth.NewToken()
		if err := e.db.CreateClient(t.Context(), bot, hash, prefix, "cli"); err != nil {
			t.Fatal(err)
		}
	}
	log := slog.New(slog.NewTextHandler(e.logs, nil))
	e.auth = auth.New(auth.Options{Clients: e.db, Clock: e.clk, Logger: log})
	e.s, err = New(Options{
		Dir: e.dir, MaxFile: testMax, URL: "https://portal.example/files", Clock: e.clk, Logger: log, Guard: e.auth,
		Active: e.db.ClientActive, Audit: func(_ context.Context, ev Event) error {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.events = append(e.events, ev)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.ts = httptest.NewServer(e.s)
	t.Cleanup(e.ts.Close)
	return e
}

func (e *env) ticket(bot string) Ticket {
	e.t.Helper()
	tk, err := e.s.NewUpload(bot)
	if err != nil {
		e.t.Fatalf("NewUpload(%s): %v", bot, err)
	}
	return tk
}

// send makes a request with the authorization of a ticket.
func (e *env) send(method, authorization string, body io.Reader) (status int, answer string) {
	e.t.Helper()
	req, err := http.NewRequestWithContext(e.t.Context(), method, e.ts.URL, body)
	if err != nil {
		e.t.Fatal(err)
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(data)
}

// upload uploads data for bot and returns its reference.
func (e *env) upload(bot string, data []byte) fileref.Ref {
	e.t.Helper()
	status, body := e.send(http.MethodPut, e.ticket(bot).Authorization, bytes.NewReader(data))
	if status != http.StatusCreated {
		e.t.Fatalf("upload: %d %s", status, body)
	}
	var out struct{ File string }
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		e.t.Fatal(err)
	}
	ref, ok := fileref.Parse(out.File)
	if !ok {
		e.t.Fatalf("upload answered %q", body)
	}
	return ref
}

// want checks how much the store counts and how many files are on the disk.
func (e *env) want(what string, used int64, onDisk int) {
	e.t.Helper()
	e.s.mu.Lock()
	got := e.s.used
	e.s.mu.Unlock()
	entries, err := os.ReadDir(e.dir)
	if err != nil {
		e.t.Fatal(err)
	}
	if got != used || len(entries) != onDisk {
		e.t.Errorf("%s: %d bytes counted, %d files on disk, want %d and %d", what, got, len(entries), used, onDisk)
	}
}

// eventually waits for what a handler does after its answer.
func (e *env) eventually(what string, ok func() bool) {
	e.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatalf("%s did not happen", what)
		}
	}
}

// idle waits until no request runs.
func (e *env) idle() {
	e.t.Helper()
	e.eventually("the end of the uploads", func() bool {
		e.s.mu.Lock()
		defer e.s.mu.Unlock()
		for _, u := range e.s.bots {
			if u.openUploads > 0 {
				return false
			}
		}
		for f := range e.s.files {
			if f.open > 0 {
				return false
			}
		}
		return true
	})
}

func sha(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestUploadAndOpen(t *testing.T) {
	e := newEnv(t)
	tk := e.ticket("alpha")
	if tk.Method != http.MethodPut || tk.URL != "https://portal.example/files" || !strings.HasPrefix(tk.Authorization, "Bearer mcpf_") ||
		!tk.ExpiresAt.Equal(e.clk.Now().Add(10*time.Minute)) || !strings.Contains(tk.Curl, "-T FILE") || !strings.Contains(tk.Curl, tk.Authorization) {
		t.Errorf("ticket = %+v", tk)
	}
	data := []byte("some content")
	status, body := e.send(http.MethodPut, tk.Authorization, bytes.NewReader(data))
	want := fmt.Sprintf("mcportal-file:sha256:%s:%d", sha(data), len(data))
	if status != http.StatusCreated || !strings.Contains(body, `"file":"`+want+`"`) || !strings.Contains(body, `"expiresAt"`) {
		t.Fatalf("upload = %d %s, want 201 with %s", status, body, want)
	}
	ref, _ := fileref.Parse(want)
	h, err := e.s.Open("alpha", ref)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(h)
	if !bytes.Equal(got, data) {
		t.Errorf("content = %q", got)
	}
	h.Close()
	// Another bot, another size, another content: one error.
	other := ref
	other.Size++
	unknown := fileref.Ref{SHA256: strings.Repeat("0", 64), Size: ref.Size}
	for name, err := range map[string]error{
		"other bot": second(e.s.Open("beta", ref)), "other size": second(e.s.Open("alpha", other)), "unknown": second(e.s.Open("alpha", unknown)),
	} {
		if err != ErrUnknownFile { //nolint:errorlint // it must be exactly this one
			t.Errorf("%s: error = %v, want %v", name, err, ErrUnknownFile)
		}
	}
	if want := []Event{{Name: EventUploaded, Bot: "alpha", SHA256: ref.SHA256, Size: ref.Size}}; !slices.Equal(e.events, want) {
		t.Errorf("events = %+v, want %+v", e.events, want)
	}
}

func second[T any](_ T, err error) error { return err }

func TestTokenWorksOnce(t *testing.T) {
	e := newEnv(t)
	authorization := e.ticket("alpha").Authorization
	const n = 50
	status := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { status[i], _ = e.send(http.MethodPut, authorization, strings.NewReader("x")) })
	}
	wg.Wait()
	count := map[int]int{}
	for _, s := range status {
		count[s]++
	}
	if count[http.StatusCreated] != 1 || count[http.StatusCreated]+count[http.StatusUnauthorized]+count[http.StatusTooManyRequests] != n {
		t.Errorf("answers = %v, want 201 exactly once and 401 or 429 for the rest", count)
	}

	// A download as well: the file is there for one request.
	tk, _, err := e.s.NewDownload("beta", []byte("content"))
	if err != nil {
		t.Fatal(err)
	}
	bodies := make([]string, n)
	for i := range n {
		wg.Go(func() { status[i], bodies[i] = e.send(http.MethodGet, tk.Authorization, nil) })
	}
	wg.Wait()
	won := 0
	for i := range n {
		if status[i] == http.StatusOK {
			won++
			if bodies[i] != "content" {
				t.Errorf("body = %q", bodies[i])
			}
		}
	}
	if won != 1 {
		t.Errorf("%d downloads with one token, want 1", won)
	}
}

func TestTokenIsStoredAsHash(t *testing.T) {
	e := newEnv(t)
	secret := strings.TrimPrefix(e.ticket("alpha").Authorization, "Bearer ")
	if len(secret) != len("mcpf_")+43 {
		t.Errorf("token has %d characters", len(secret))
	}
	if _, ok := e.s.tokens[secret]; ok || len(e.s.tokens) != 1 {
		t.Errorf("the token itself is stored")
	}
}

func TestBadTokensGetOneAnswer(t *testing.T) {
	e := newEnv(t)
	used := e.ticket("alpha").Authorization
	if status, body := e.send(http.MethodPut, used, strings.NewReader("x")); status != http.StatusCreated {
		t.Fatalf("upload: %d %s", status, body)
	}
	expired := e.ticket("alpha").Authorization
	e.clk.Advance(TokenTTL)
	disabled := e.ticket("beta").Authorization
	if err := e.db.RevokeClient(t.Context(), "beta", "cli"); err != nil {
		t.Fatal(err)
	}
	_, want := e.send(http.MethodPut, "", strings.NewReader("x"))
	for name, a := range map[string]string{
		"used": used, "expired": expired, "disabled bot": disabled, "unknown": "Bearer mcpf_" + strings.Repeat("A", 43), "no file token": "Bearer mcp_" + strings.Repeat("A", 43),
	} {
		if status, body := e.send(http.MethodPut, a, strings.NewReader("x")); status != http.StatusUnauthorized || body != want {
			t.Errorf("%s: %d %q, want 401 %q", name, status, body, want)
		}
	}
	e.want("after the refused uploads", 1, 1)
}

func TestTokenExpiresOnTime(t *testing.T) {
	e := newEnv(t)
	a := e.ticket("alpha").Authorization
	e.clk.Advance(TokenTTL - time.Second)
	if status, _ := e.send(http.MethodPut, a, strings.NewReader("x")); status != http.StatusCreated {
		t.Errorf("one second early: %d, want 201", status)
	}
}

func TestWrongMethodKeepsTheToken(t *testing.T) {
	e := newEnv(t)
	up := e.ticket("alpha").Authorization
	down, _, err := e.s.NewDownload("alpha", []byte("content"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ method, authorization string }{
		{http.MethodGet, up}, {http.MethodPost, up}, {http.MethodDelete, up}, {http.MethodPut, down.Authorization}, {http.MethodHead, down.Authorization},
	} {
		if status, _ := e.send(c.method, c.authorization, nil); status != http.StatusMethodNotAllowed {
			t.Errorf("%s: %d, want 405", c.method, status)
		}
	}
	if status, _ := e.send(http.MethodPut, up, strings.NewReader("x")); status != http.StatusCreated {
		t.Errorf("upload after the wrong methods: %d, want 201", status)
	}
	if status, body := e.send(http.MethodGet, down.Authorization, nil); status != http.StatusOK || body != "content" {
		t.Errorf("download after the wrong methods: %d %q", status, body)
	}
}

func TestSizeLimit(t *testing.T) {
	e := newEnv(t)
	fits, over := bytes.Repeat([]byte("a"), testMax), bytes.Repeat([]byte("a"), testMax+1)
	// unsized hides the size, so that the client sends no Content-Length.
	unsized := func(b []byte) io.Reader { return struct{ io.Reader }{bytes.NewReader(b)} }

	declared := e.ticket("alpha").Authorization
	if status, _ := e.send(http.MethodPut, declared, bytes.NewReader(over)); status != http.StatusRequestEntityTooLarge {
		t.Errorf("with Content-Length: %d, want 413", status)
	}
	e.want("after 413 with Content-Length", 0, 0)
	// Nothing was transferred, so the token is still good.
	if status, _ := e.send(http.MethodPut, declared, bytes.NewReader(fits)); status != http.StatusCreated {
		t.Errorf("largest file: %d, want 201", status)
	}
	e.idle()
	e.want("after the largest file", testMax, 1)

	if status, _ := e.send(http.MethodPut, e.ticket("beta").Authorization, unsized(over)); status != http.StatusRequestEntityTooLarge {
		t.Errorf("without Content-Length: %d, want 413", status)
	}
	e.idle()
	e.want("after 413 without Content-Length", testMax, 1)
	if status, _ := e.send(http.MethodPut, e.ticket("beta").Authorization, unsized([]byte("small"))); status != http.StatusCreated {
		t.Errorf("small file without Content-Length: %d, want 201", status)
	}
	e.idle()
	e.want("after a small file without Content-Length", testMax+5, 2)
}

func TestAbortedUploadLeavesNothing(t *testing.T) {
	e := newEnv(t)
	authorization := e.ticket("alpha").Authorization
	ctx, cancel := context.WithCancel(t.Context())
	pr, pw := io.Pipe()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, e.ts.URL, pr)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = 500
	req.Header.Set("Authorization", authorization)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if res, err := http.DefaultClient.Do(req); err == nil {
			res.Body.Close()
		}
	}()
	if _, err := pw.Write([]byte("the first part")); err != nil {
		t.Fatal(err)
	}
	e.eventually("the start of the upload", func() bool {
		entries, _ := os.ReadDir(e.dir)
		return len(entries) == 1
	})
	e.want("while it runs", 500, 1)
	cancel()
	pw.Close()
	<-done
	e.idle()
	e.want("after the abort", 0, 0)
	if status, _ := e.send(http.MethodPut, authorization, strings.NewReader("x")); status != http.StatusUnauthorized {
		t.Errorf("token of the aborted upload: %d, want 401", status)
	}
}

func TestStalledUploadEnds(t *testing.T) {
	e := newEnv(t)
	e.s.opts.TransferTimeout = 100 * time.Millisecond
	pr, pw := io.Pipe()
	t.Cleanup(func() { pw.Close() })
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, e.ts.URL, pr)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = 500
	req.Header.Set("Authorization", e.ticket("alpha").Authorization)
	go func() {
		if res, err := http.DefaultClient.Do(req); err == nil {
			res.Body.Close()
		}
	}()
	e.idle()
	e.want("after the deadline", 0, 0)
}

func TestModesSymlinkAndEmptyAtStart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "transfers")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "old"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(t.TempDir(), "keep")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(keep), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{Dir: dir, MaxFile: testMax})
	if err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("left over at the start: %v", entries)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("a file behind a link was deleted: %v", err)
	}
	if _, _, err := s.NewDownload("alpha", []byte("x")); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(dir)
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("%d files, want 1", len(entries))
	}
	file, _ := entries[0].Info()
	if fi.Mode().Perm() != 0o700 || file.Mode().Perm() != 0o600 {
		t.Errorf("modes = %v and %v, want 0700 and 0600", fi.Mode(), file.Mode())
	}

	link := filepath.Join(t.TempDir(), "transfers")
	if err := os.Symlink(filepath.Dir(keep), link); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Options{Dir: link, MaxFile: testMax}); err == nil {
		t.Error("a symbolic link was accepted")
	}
	if err := Clear(link); err == nil {
		t.Error("Clear followed a symbolic link")
	}
	if _, err := New(Options{Dir: keep, MaxFile: testMax}); err == nil {
		t.Error("a file was accepted")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("the target of the link was emptied: %v", err)
	}
	if err := Clear(dir); err != nil {
		t.Error(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("left over after Clear: %v", entries)
	}
	if err := Clear(filepath.Join(dir, "none")); err != nil {
		t.Errorf("Clear without a directory: %v", err)
	}
}

func TestUploadQuota(t *testing.T) {
	e := newEnv(t)
	var refs []fileref.Ref
	for i := range MaxUploads {
		refs = append(refs, e.upload("alpha", []byte{byte(i)}))
		e.clk.Advance(time.Second)
	}
	other := e.upload("beta", []byte("other"))
	// The oldest is held open: it makes room, but can still be read.
	h, err := e.s.Open("alpha", refs[0])
	if err != nil {
		t.Fatal(err)
	}
	e.upload("alpha", []byte("one more"))
	e.idle()
	if _, err := e.s.Open("alpha", refs[0]); !errors.Is(err, ErrUnknownFile) {
		t.Errorf("the oldest file: %v, want %v", err, ErrUnknownFile)
	}
	e.want("with the oldest still open", 4+5+8, MaxUploads+1)
	if data, err := io.ReadAll(h); err != nil || !bytes.Equal(data, []byte{0}) {
		t.Errorf("reading the file that made room: %v %v", data, err)
	}
	h.Close()
	e.want("after it was closed", 3+5+8, MaxUploads+1)
	for _, c := range []struct {
		bot string
		ref fileref.Ref
	}{{"alpha", refs[1]}, {"beta", other}} {
		h, err := e.s.Open(c.bot, c.ref)
		if err != nil {
			t.Fatalf("%s lost a file: %v", c.bot, err)
		}
		h.Close()
	}

	// The same content again takes no second place, and starts its time anew.
	e.upload("alpha", []byte{1})
	e.idle()
	e.want("after the same content again", 3+5+8, MaxUploads+1)
}

func TestOpenUploadsLimit(t *testing.T) {
	e := newEnv(t)
	first := e.ticket("alpha").Authorization
	for range MaxOpenUploads - 1 {
		e.ticket("alpha")
	}
	if _, err := e.s.NewUpload("alpha"); !errors.Is(err, ErrTooManyUploads) {
		t.Errorf("one too many: %v, want %v", err, ErrTooManyUploads)
	}
	e.ticket("beta")
	if status, _ := e.send(http.MethodPut, first, strings.NewReader("x")); status != http.StatusCreated {
		t.Fatalf("upload: %d", status)
	}
	e.eventually("the end of the upload", func() bool { _, err := e.s.NewUpload("alpha"); return err == nil })
	if _, err := e.s.NewUpload("alpha"); !errors.Is(err, ErrTooManyUploads) {
		t.Errorf("one too many: %v, want %v", err, ErrTooManyUploads)
	}
	e.clk.Advance(TokenTTL)
	e.ticket("alpha")
}

func TestTotalQuota(t *testing.T) {
	e := newEnv(t)
	full := bytes.Repeat([]byte("a"), testMax)
	for i := range TotalFactor / MaxDownloadFactor {
		for range MaxDownloadFactor {
			if _, _, err := e.s.NewDownload(fmt.Sprintf("bot%d", i), full); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, _, err := e.s.NewDownload("alpha", []byte("x")); !errors.Is(err, ErrFull) {
		t.Errorf("download into the full store: %v, want %v", err, ErrFull)
	}
	authorization := e.ticket("alpha").Authorization
	if status, _ := e.send(http.MethodPut, authorization, strings.NewReader("x")); status != http.StatusInsufficientStorage {
		t.Errorf("upload into the full store: %d, want 507", status)
	}
	e.want("full", TotalFactor*testMax, TotalFactor)
	// The token was not used up, and the files expire at the same moment.
	e.clk.Advance(TokenTTL - time.Second)
	if status, _ := e.send(http.MethodPut, authorization, strings.NewReader("x")); status != http.StatusInsufficientStorage {
		t.Errorf("second try: %d, want 507", status)
	}
	e.clk.Advance(time.Second)
	e.upload("alpha", []byte("x"))
	e.want("after the files expired", 1, 1)
}

// A running upload counts with its announced size, or with the largest one.
func TestRunningUploadCounts(t *testing.T) {
	e := newEnv(t)
	key := func() string { return e.ticket("alpha").key }
	if _, err := e.s.beginUpload(key(), TotalFactor*testMax-10); err != nil {
		t.Fatal(err)
	}
	if status, _ := e.send(http.MethodPut, e.ticket("beta").Authorization, strings.NewReader("eleven byte")); status != http.StatusInsufficientStorage {
		t.Errorf("upload next to a running one: %d, want 507", status)
	}
	if status, _ := e.send(http.MethodPut, e.ticket("beta").Authorization, struct{ io.Reader }{strings.NewReader("x")}); status != http.StatusInsufficientStorage {
		t.Errorf("upload of an unknown size: %d, want 507", status)
	}
}

func TestDownloadQuotaPerBot(t *testing.T) {
	e := newEnv(t)
	var first Ticket
	for i := range MaxDownloads {
		tk, _, err := e.s.NewDownload("alpha", []byte{byte(i)})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = tk
		}
	}
	if _, _, err := e.s.NewDownload("alpha", []byte("x")); !errors.Is(err, ErrTooManyFiles) {
		t.Errorf("file %d: %v, want %v", MaxDownloads+1, err, ErrTooManyFiles)
	}
	// Nothing made room: the first link still works, and then there is room.
	if status, body := e.send(http.MethodGet, first.Authorization, nil); status != http.StatusOK || body != "\x00" {
		t.Errorf("first link: %d %q", status, body)
	}
	e.eventually("room for one more", func() bool { _, _, err := e.s.NewDownload("alpha", []byte("x")); return err == nil })

	full := bytes.Repeat([]byte("a"), testMax)
	for range MaxDownloadFactor {
		if _, _, err := e.s.NewDownload("beta", full); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := e.s.NewDownload("beta", []byte("x")); !errors.Is(err, ErrTooManyFiles) {
		t.Errorf("more than %d times the limit: %v, want %v", MaxDownloadFactor, err, ErrTooManyFiles)
	}
	e.clk.Advance(TokenTTL)
	if _, _, err := e.s.NewDownload("beta", full); err != nil {
		t.Errorf("after the files expired: %v", err)
	}
}

func TestDownload(t *testing.T) {
	e := newEnv(t)
	data := []byte("<script>content</script>")
	tk, ref, err := e.s.NewDownload("alpha", data)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Method != http.MethodGet || !strings.Contains(tk.Curl, "-o FILE") || ref.SHA256 != sha(data) || ref.Size != int64(len(data)) {
		t.Errorf("ticket = %+v, ref = %+v", tk, ref)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, e.ts.URL, nil)
	req.Header.Set("Authorization", tk.Authorization)
	req.Header.Set("Origin", "https://evil.example")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if body, _ := io.ReadAll(res.Body); !bytes.Equal(body, data) {
		t.Errorf("body = %q", body)
	}
	for k, want := range map[string]string{
		"Content-Type": "application/octet-stream", "Content-Disposition": `attachment; filename="mcportal-file"`,
		"X-Content-Type-Options": "nosniff", "Cache-Control": "no-store", "Access-Control-Allow-Origin": "",
	} {
		if got := res.Header.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	e.eventually("the end of the download", func() bool { e.s.mu.Lock(); defer e.s.mu.Unlock(); return e.s.used == 0 })
	e.want("after the download", 0, 0)
	e.mu.Lock()
	defer e.mu.Unlock()
	if want := []Event{{Name: EventDownloaded, Bot: "alpha", SHA256: ref.SHA256, Size: ref.Size}}; !slices.Equal(e.events, want) {
		t.Errorf("events = %+v, want %+v", e.events, want)
	}
}

func TestTooLargeDownloadAndRevoke(t *testing.T) {
	e := newEnv(t)
	if _, _, err := e.s.NewDownload("alpha", make([]byte, testMax+1)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("error = %v, want %v", err, ErrTooLarge)
	}
	tk, _, err := e.s.NewDownload("alpha", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	e.s.Revoke(tk)
	e.want("after Revoke", 0, 0)
	if status, _ := e.send(http.MethodGet, tk.Authorization, nil); status != http.StatusUnauthorized {
		t.Errorf("revoked link: %d, want 401", status)
	}
	if len(e.s.bots) != 0 {
		t.Errorf("bots left: %v", e.s.bots)
	}
}

// Run deletes expired files without any request.
func TestRunDeletesWhatExpired(t *testing.T) {
	e := newEnv(t)
	ref := e.upload("alpha", []byte("up"))
	if _, _, err := e.s.NewDownload("alpha", []byte("down")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); e.s.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	on := func(n int) func() bool {
		return func() bool { entries, _ := os.ReadDir(e.dir); return len(entries) == n }
	}
	step := func(d time.Duration) {
		if !e.clk.WaitForTimers(1, 10*time.Second) {
			t.Fatal("Run set no timer")
		}
		e.clk.Advance(d)
	}
	e.idle()
	step(TokenTTL)
	e.eventually("deleting the download", on(1))
	step(UploadTTL - TokenTTL - time.Second)
	if h, err := e.s.Open("alpha", ref); err != nil {
		t.Errorf("one second early: %v", err)
	} else {
		h.Close()
	}
	step(sweepEvery)
	e.eventually("deleting the upload", on(0))
}

func TestFailuresCountWithThoseOfTheHub(t *testing.T) {
	e := newEnv(t)
	good := e.ticket("alpha").Authorization
	hub := httptest.NewServer(e.auth.Middleware(http.NotFoundHandler()))
	t.Cleanup(hub.Close)
	tryHub := func() int {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, hub.URL, nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	for i := range 10 {
		status := 0
		if i%2 == 0 {
			status = tryHub()
		} else {
			status, _ = e.send(http.MethodPut, "Bearer mcpf_"+strings.Repeat("A", 43), nil)
		}
		if status != http.StatusUnauthorized {
			t.Fatalf("failure %d: %d, want 401", i+1, status)
		}
	}
	if n := strings.Count(e.logs.String(), "authentication failure from 127.0.0.1"); n != 10 {
		t.Errorf("%d log lines for fail2ban, want 10", n)
	}
	if status, _ := e.send(http.MethodPut, "", nil); status != http.StatusTooManyRequests {
		t.Errorf("/files after 10 failures: %d, want 429", status)
	}
	if status := tryHub(); status != http.StatusTooManyRequests {
		t.Errorf("/hub after 10 failures: %d, want 429", status)
	}
	// Like on /hub, a good token works during the block.
	if status, _ := e.send(http.MethodPut, good, strings.NewReader("x")); status != http.StatusCreated {
		t.Errorf("good token during the block: %d, want 201", status)
	}
}

type busyGuard struct{ *auth.Authenticator }

func (busyGuard) Acquire(string) (func(), bool) { return nil, false }

func TestBotLimitsHold(t *testing.T) {
	e := newEnv(t)
	authorization := e.ticket("alpha").Authorization
	e.s.opts.Guard = busyGuard{e.auth}
	if status, _ := e.send(http.MethodPut, authorization, strings.NewReader("x")); status != http.StatusTooManyRequests {
		t.Errorf("bot over its limits: %d, want 429", status)
	}
	e.s.opts.Guard = e.auth
	if status, _ := e.send(http.MethodPut, authorization, strings.NewReader("x")); status != http.StatusCreated {
		t.Errorf("afterwards: %d, want 201", status)
	}
}

func TestFailingBotLookupIs503(t *testing.T) {
	e := newEnv(t)
	e.s.opts.Active = func(context.Context, string) (bool, error) { return true, errors.New("database is gone") }
	status, body := e.send(http.MethodPut, e.ticket("alpha").Authorization, strings.NewReader("x"))
	if status != http.StatusServiceUnavailable || strings.Contains(body, "database") {
		t.Errorf("answer = %d %q, want 503 without the reason", status, body)
	}
}

func TestLogHasNoTokenAndNoContent(t *testing.T) {
	e := newEnv(t)
	e.upload("alpha", []byte("PRIVATE-CONTENT"))
	tk, _, err := e.s.NewDownload("alpha", []byte("PRIVATE-CONTENT"))
	if err != nil {
		t.Fatal(err)
	}
	e.send(http.MethodGet, tk.Authorization, nil)
	e.send(http.MethodGet, tk.Authorization, nil)
	if logs := e.logs.String(); strings.Contains(logs, "mcpf_") || strings.Contains(logs, "PRIVATE-CONTENT") || !strings.Contains(logs, EventUploaded) {
		t.Errorf("log = %s", logs)
	}
}
