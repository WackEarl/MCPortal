package upstream

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
)

func rpcErrorBody(id, code string) string {
	return `{"jsonrpc":"2.0","id":` + id + `,"error":{"code":` + code + `,"message":"Session not found"}}`
}

// forgetfulSession connects to a server that, once forget is called, answers
// every request with status and body.
func forgetfulSession(t *testing.T, status int, body string) (s *Session, forget func()) {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "1.0.0"}, &mcp.ServerOptions{SupportedProtocolVersions: []string{oldProtocol}})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	var gone atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !gone.Load() {
			h.ServeHTTP(w, r)
			return
		}
		if body != "" {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(ts.Close)
	s = connect(t.Context(), t, &config.Server{Name: "remote", Kind: config.KindHTTP, URL: ts.URL}, Options{})
	return s, func() { gone.Store(true) }
}

func TestSessionNotFound(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"empty body", ""},
		{"id null", rpcErrorBody("null", "-32600")},
		{"id server-error code -32600", rpcErrorBody(`"server-error"`, "-32600")},
		{"id server-error code -32001", rpcErrorBody(`"server-error"`, "-32001")},
	} {
		t.Run("Ping/"+tc.name, func(t *testing.T) {
			s, forget := forgetfulSession(t, http.StatusNotFound, tc.body)
			forget()
			if err := s.Ping(t.Context()); !errors.Is(err, ErrTransport) {
				t.Errorf("Ping() of a forgotten session error = %v, want ErrTransport", err)
			}
		})
		t.Run("Call/"+tc.name, func(t *testing.T) {
			s, forget := forgetfulSession(t, http.StatusNotFound, tc.body)
			forget()
			if _, err := s.Call(t.Context(), "echo", nil, time.Minute); !errors.Is(err, ErrTransport) {
				t.Errorf("Call() of a forgotten session error = %v, want ErrTransport", err)
			}
		})
	}

	// Other status codes keep their meaning: the server answered.
	t.Run("Call/status 400", func(t *testing.T) {
		s, forget := forgetfulSession(t, http.StatusBadRequest, rpcErrorBody(`"server-error"`, "-32600"))
		forget()
		if _, err := s.Call(t.Context(), "echo", nil, time.Minute); !errors.Is(err, ErrProtocol) {
			t.Errorf("Call() answered with 400 error = %v, want ErrProtocol", err)
		}
	})

	// Without a session ID there is no session to lose.
	t.Run("no session ID keeps the body", func(t *testing.T) {
		body := rpcErrorBody(`"server-error"`, "-32600")
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(ts.Close)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		res, err := headerTransport{base: ts.Client().Transport}.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		got, err := io.ReadAll(res.Body)
		if err != nil || string(got) != body {
			t.Errorf("body = %q, %v, want %q", got, err, body)
		}
	})
}
