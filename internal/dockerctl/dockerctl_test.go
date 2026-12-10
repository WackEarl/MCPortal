package dockerctl

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeProxy is a socket proxy with containers by name.
type fakeProxy struct {
	mu      sync.Mutex
	running map[string]bool
	calls   []string
	// startStatus overrides the start answer when set.
	startStatus int
}

func (f *fakeProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
	rest, ok := strings.CutPrefix(r.URL.Path, "/containers/")
	if !ok {
		http.Error(w, `{"message":"forbidden"}`, http.StatusForbidden)
		return
	}
	name, op, _ := strings.Cut(rest, "/")
	running, exists := f.running[name]
	if !exists {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"No such container: ` + name + `"}`))
		return
	}
	switch {
	case r.Method == http.MethodGet && op == "json":
		if running {
			_, _ = w.Write([]byte(`{"State":{"Running":true}}`))
		} else {
			_, _ = w.Write([]byte(`{"State":{"Running":false}}`))
		}
	case r.Method == http.MethodPost && op == "start":
		if f.startStatus != 0 {
			w.WriteHeader(f.startStatus)
			_, _ = w.Write([]byte(`{"message":"port is already allocated"}`))
			return
		}
		if running {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		f.running[name] = true
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && op == "stop":
		if !running {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		f.running[name] = false
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusForbidden)
	}
}

func newProxy(t *testing.T, running map[string]bool) (*fakeProxy, *Client) {
	t.Helper()
	f := &fakeProxy{running: running}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, New(srv.URL, nil)
}

func TestStartStop(t *testing.T) {
	f, c := newProxy(t, map[string]bool{"browser": false})
	ctx := t.Context()
	started, err := c.Start(ctx, "browser")
	if err != nil || !started {
		t.Fatalf("Start() = %v, %v; want true, nil", started, err)
	}
	if running, err := c.Running(ctx, "browser"); err != nil || !running {
		t.Fatalf("Running() = %v, %v; want true, nil", running, err)
	}
	if err := c.Stop(ctx, "browser", 7*time.Second); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	// A second stop is fine (304).
	if err := c.Stop(ctx, "browser", time.Second); err != nil {
		t.Fatalf("Stop() again = %v", err)
	}
	want := []string{
		"GET /containers/browser/json",
		"POST /containers/browser/start",
		"GET /containers/browser/json",
		"POST /containers/browser/stop?t=7",
		"POST /containers/browser/stop?t=1",
	}
	if strings.Join(f.calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls =\n%s\nwant\n%s", strings.Join(f.calls, "\n"), strings.Join(want, "\n"))
	}
}

func TestStartAdoptsRunningContainer(t *testing.T) {
	f, c := newProxy(t, map[string]bool{"browser": true})
	started, err := c.Start(t.Context(), "browser")
	if err != nil || started {
		t.Fatalf("Start() = %v, %v; want false, nil", started, err)
	}
	if len(f.calls) != 1 {
		t.Errorf("calls = %v, want only the inspect", f.calls)
	}
}

func TestStartRace304IsAdopted(t *testing.T) {
	f, c := newProxy(t, map[string]bool{"browser": false})
	f.startStatus = http.StatusNotModified
	started, err := c.Start(t.Context(), "browser")
	if err != nil || started {
		t.Fatalf("Start() = %v, %v; want false, nil", started, err)
	}
}

func TestErrors(t *testing.T) {
	f, c := newProxy(t, map[string]bool{"browser": false})
	ctx := t.Context()
	if _, err := c.Start(ctx, "missing"); !errors.Is(err, ErrNoSuchContainer) {
		t.Errorf("Start(missing) = %v, want ErrNoSuchContainer", err)
	}
	if err := c.Stop(ctx, "missing", time.Second); !errors.Is(err, ErrNoSuchContainer) {
		t.Errorf("Stop(missing) = %v, want ErrNoSuchContainer", err)
	}
	f.startStatus = http.StatusInternalServerError
	_, err := c.Start(ctx, "browser")
	if err == nil || !strings.Contains(err.Error(), "port is already allocated") {
		t.Errorf("Start() = %v, want the proxy message", err)
	}
}

func TestNamesAreEscaped(t *testing.T) {
	f, c := newProxy(t, map[string]bool{})
	_, _ = c.Running(t.Context(), "../images/json")
	if len(f.calls) != 1 || !strings.HasPrefix(f.calls[0], "GET /containers/..%2Fimages%2Fjson/json") {
		t.Errorf("calls = %v, want an escaped name", f.calls)
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	var hit atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit.Store(true) }))
	t.Cleanup(other.Close)
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redir.Close)
	c := New(redir.URL, nil)
	if _, err := c.Start(t.Context(), "browser"); err == nil {
		t.Error("Start() through a redirect succeeded")
	}
	if hit.Load() {
		t.Error("redirect was followed")
	}
}

func TestMalformedInspect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	t.Cleanup(srv.Close)
	if _, err := New(srv.URL, nil).Running(t.Context(), "x"); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Errorf("Running() = %v, want malformed answer", err)
	}
}

// When the answer to the start request is lost (timeout, cancelled context),
// the container may be running because of us: the caller must stop it.
func TestStartWithLostAnswerReportsStarted(t *testing.T) {
	var running atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"State":{"Running":` + strconv.FormatBool(running.Load()) + `}}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			running.Store(true)
			<-r.Context().Done() // the answer never comes
		}
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	started, err := New(srv.URL, nil).Start(ctx, "browser")
	if err == nil {
		t.Fatal("Start() succeeded without an answer")
	}
	if !started {
		t.Error("started = false: the container is running and nobody would stop it")
	}
}
