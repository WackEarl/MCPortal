package upstream

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
)

const (
	oldProtocol = "2025-06-18"
	newProtocol = "2026-07-28" // the SDK's newest version, which servers negotiate by default
)

// pingUpstream is an HTTP server that records the methods it receives and
// answers "ping" and "server/discover" through hooks.
type pingUpstream struct {
	*httptest.Server
	mu      sync.Mutex
	methods []string
	// onPing and onDiscover, when set, replace the answer of the method.
	onPing, onDiscover func(ctx context.Context) error
	// gone makes the server answer every request with 404, as a server
	// that forgot the session does.
	gone atomic.Bool
	// release ends the requests that hooks hold back.
	release chan struct{}
	once    sync.Once
}

func (p *pingUpstream) releaseHeld() { p.once.Do(func() { close(p.release) }) }

// newPingUpstream starts the server. Only a stateless server negotiates
// 2026-07-28; a stateful one stays on the versions that use initialize.
func newPingUpstream(t *testing.T, stateless bool, versions ...string) *pingUpstream {
	t.Helper()
	p := &pingUpstream{release: make(chan struct{})}
	srv := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "1.0.0"}, &mcp.ServerOptions{SupportedProtocolVersions: versions})
	srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			p.mu.Lock()
			p.methods = append(p.methods, method)
			p.mu.Unlock()
			switch {
			case method == "ping" && p.onPing != nil:
				return nil, p.onPing(ctx)
			case method == "server/discover" && p.onDiscover != nil:
				return nil, p.onDiscover(ctx)
			}
			return next(ctx, method, req)
		}
	})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: stateless})
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.gone.Load() {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(p.Close)
	t.Cleanup(p.releaseHeld)
	return p
}

func (p *pingUpstream) seen(method string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(slices.DeleteFunc(slices.Clone(p.methods), func(m string) bool { return m != method }))
}

func (p *pingUpstream) session(t *testing.T) *Session {
	t.Helper()
	return connect(t.Context(), t, &config.Server{Name: "remote", Kind: config.KindHTTP, URL: p.URL}, Options{})
}

func rpcError(code int64) func(context.Context) error {
	return func(context.Context) error { return &jsonrpc.Error{Code: code, Message: "answered"} }
}

// Any JSON-RPC error answer proves the server is alive, whatever its code:
// servers that implement no ping answer -32601.
func TestPingErrorAnswerMeansAlive(t *testing.T) {
	for _, code := range []int64{jsonrpc.CodeMethodNotFound, jsonrpc.CodeInvalidRequest, jsonrpc.CodeInvalidParams, jsonrpc.CodeInternalError} {
		t.Run(strconv.FormatInt(code, 10), func(t *testing.T) {
			p := newPingUpstream(t, false, oldProtocol)
			p.onPing = rpcError(code)
			s := p.session(t)
			if err := s.Ping(t.Context()); err != nil {
				t.Errorf("Ping() with the server answering code %d error = %v, want nil", code, err)
			}
			if n := p.seen("ping"); n != 1 {
				t.Errorf("ping requests = %d, want 1", n)
			}
			if n := p.seen("server/discover"); n != 0 {
				t.Errorf("server/discover requests on protocol %s = %d, want 0", oldProtocol, n)
			}
		})
	}
}

// -32000 and -32001 say that the connection or the session is gone, so they
// still count as a failed ping.
func TestPingLostSessionCodesFail(t *testing.T) {
	for _, code := range []int64{-32000, -32001} {
		p := newPingUpstream(t, false, oldProtocol)
		p.onPing = rpcError(code)
		s := p.session(t)
		if err := s.Ping(t.Context()); err == nil {
			t.Errorf("Ping() with the server answering code %d error = nil, want error", code)
		}
	}
}

func TestPingTimeoutFails(t *testing.T) {
	p := newPingUpstream(t, false, oldProtocol)
	p.onPing = func(ctx context.Context) error {
		select {
		case <-ctx.Done():
		case <-p.release:
		}
		return ctx.Err()
	}
	s := p.session(t)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	err := s.Ping(ctx)
	p.releaseHeld() // the session cannot close while a request is held
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Ping() of a server that never answers error = %v, want DeadlineExceeded", err)
	}
}

func TestPingLostSessionOverHTTPFails(t *testing.T) {
	p := newPingUpstream(t, false, oldProtocol)
	s := p.session(t)
	p.gone.Store(true)
	if err := s.Ping(t.Context()); !errors.Is(err, ErrTransport) {
		t.Errorf("Ping() after the server forgot the session error = %v, want ErrTransport", err)
	}
}

// server/discover replaces ping from 2026-07-28 on, and only from then on.
func TestPingUsesDiscoverOnlyOnNewProtocol(t *testing.T) {
	p := newPingUpstream(t, true)
	s := p.session(t)
	before := p.seen("server/discover")
	if err := s.Ping(t.Context()); err != nil {
		t.Fatalf("Ping() on protocol %s error = %v", newProtocol, err)
	}
	if n := p.seen("server/discover") - before; n != 1 {
		t.Errorf("server/discover requests by Ping() on protocol %s = %d, want 1", newProtocol, n)
	}
	if n := p.seen("ping"); n != 0 {
		t.Errorf("ping requests on protocol %s = %d, want 0", newProtocol, n)
	}
}

func TestPingDiscoverErrorAnswerMeansAlive(t *testing.T) {
	p := newPingUpstream(t, true)
	s := p.session(t)
	p.onDiscover = rpcError(jsonrpc.CodeInternalError)
	if err := s.Ping(t.Context()); err != nil {
		t.Errorf("Ping() with server/discover answering an error error = %v, want nil", err)
	}
	p.onDiscover = rpcError(-32001)
	if err := s.Ping(t.Context()); err == nil {
		t.Error("Ping() with server/discover answering -32001 error = nil, want error")
	}
}
