package upstream

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"

	"github.com/WackEarl/mcportal/internal/config"
)

func errorTextServer() *config.Server {
	return &config.Server{Name: "remote", Kind: config.KindHTTP, URL: "http://upstream.invalid/mcp", Headers: map[string]string{"X-Key": "configured-value"}}
}

func TestErrorTextAndChain(t *testing.T) {
	s := &Session{scrub: newScrubber(errorTextServer())}
	tests := []struct {
		name    string
		code    int64
		message string
		want    string
		class   error
	}{
		{"answer", -32602, "bad configured-value", "bad [redacted]", ErrProtocol},
		{"answer without a value", -32602, "bad request", "bad request", ErrProtocol},
		{"not delivered", codeRejectedByTransport, "bad configured-value", "bad [redacted]", ErrTransport},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := &jsonrpc.Error{Code: tt.code, Message: tt.message, Data: []byte(`"configured-value"`)}
			wrapped := fmt.Errorf("calling: %w", raw)
			err := s.classify(context.Background(), wrapped)
			if !errors.Is(err, tt.class) {
				t.Fatalf("classify() = %v, want %v", err, tt.class)
			}
			if errors.Is(err, wrapped) || errors.Unwrap(err) != nil {
				t.Error("the original error is still reachable")
			}
			if got := err.Error(); !strings.Contains(got, tt.want) || strings.Contains(got, "configured-value") {
				t.Errorf("Error() = %q, want %q", got, tt.want)
			}
			je, ok := errors.AsType[*jsonrpc.Error](err)
			if ok != errors.Is(tt.class, ErrProtocol) {
				t.Fatalf("JSON-RPC error in the chain = %v", ok)
			}
			if ok && (je == raw || je.Code != tt.code || je.Message != tt.want || je.Data != nil) {
				t.Errorf("JSON-RPC error = %d %q %s", je.Code, je.Message, je.Data)
			}
		})
	}
}

func TestErrorTextValuesWithCommonStart(t *testing.T) {
	srv := errorTextServer()
	srv.Headers = map[string]string{"A": "acme", "B": "acme-9f8e7d"}
	for range 200 {
		if got := newScrubber(srv).text("key acme-9f8e7d"); got != "key [redacted]" {
			t.Fatalf("text() = %q", got)
		}
	}
}

func TestErrorTextQueryValues(t *testing.T) {
	srv := errorTextServer()
	srv.URL = "http://upstream.invalid/mcp?key=first%2Fvalue&other=second-value&n=1"
	got := newScrubber(srv).text("a first%2Fvalue b first/value c second-value n=1")
	if want := "a [redacted] b [redacted] c [redacted] n=1"; got != want {
		t.Errorf("text() = %q, want %q", got, want)
	}
}
