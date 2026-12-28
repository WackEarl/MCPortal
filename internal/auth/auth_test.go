package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/store"
)

func TestNewToken(t *testing.T) {
	token, hash, prefix := NewToken()
	if !regexp.MustCompile(`^mcp_[A-Za-z0-9_-]{43}$`).MatchString(token) {
		t.Errorf("token %q has the wrong format", token)
	}
	if hash != HashToken(token) || len(hash) != 64 || strings.Contains(hash, token) {
		t.Errorf("hash = %q", hash)
	}
	if prefix != token[:12] {
		t.Errorf("prefix = %q", prefix)
	}
	if other, _, _ := NewToken(); other == token {
		t.Error("two equal tokens")
	}
}

type env struct {
	a     *Authenticator
	st    *store.Store
	clk   *clock.Fake
	logs  *syncBuffer
	token string
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newEnv(t *testing.T, opts Options) *env {
	t.Helper()
	clk := clock.NewFake(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "data"), clk)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	token, hash, prefix := NewToken()
	if err := st.CreateClient(t.Context(), "alpha", hash, prefix, "test"); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	opts.Clients, opts.Clock, opts.Logger = st, clk, slog.New(slog.NewJSONHandler(logs, nil))
	return &env{a: New(opts), st: st, clk: clk, logs: logs, token: token}
}

func (e *env) do(t *testing.T, h http.Handler, header, remote string, xff ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/hub", nil)
	if header != "" {
		req.Header.Set("Authorization", header)
	}
	for _, x := range xff {
		req.Header.Add("X-Forwarded-For", x)
	}
	if remote != "" {
		req.RemoteAddr = remote
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

var echoBot = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	bot, _ := Bot(r.Context())
	_, _ = w.Write([]byte(bot))
})

func TestMiddlewareAcceptsOnlyValidTokens(t *testing.T) {
	e := newEnv(t, Options{})
	h := e.a.Middleware(echoBot)
	if rec := e.do(t, h, "Bearer "+e.token, ""); rec.Code != http.StatusOK || rec.Body.String() != "alpha" {
		t.Errorf("valid token: %d %q", rec.Code, rec.Body.String())
	}
	if rec := e.do(t, h, "bearer "+e.token, ""); rec.Code != http.StatusOK {
		t.Errorf("lower-case scheme: %d", rec.Code)
	}
	wrong := e.token[:len(e.token)-1] + "A"
	if wrong == e.token {
		wrong = e.token[:len(e.token)-1] + "B"
	}
	for name, header := range map[string]string{
		"missing": "", "basic": "Basic " + e.token, "no prefix": "Bearer " + e.token[4:],
		"short": "Bearer mcp_abc", "same prefix, other secret": "Bearer " + wrong,
	} {
		rec := e.do(t, h, header, "")
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	if !strings.Contains(e.logs.String(), `"msg":"authentication failure from 192.0.2.1"`) {
		t.Errorf("no fail2ban line in %s", e.logs.String())
	}
	if strings.Contains(e.logs.String(), e.token[12:]) {
		t.Error("token in the log")
	}
	clients, _ := e.st.ListClients(t.Context())
	if clients[0].LastUsedAt.IsZero() {
		t.Error("last use not recorded")
	}
}

func TestRevokeAndRotate(t *testing.T) {
	e := newEnv(t, Options{})
	h := e.a.Middleware(echoBot)
	newToken, hash, prefix := NewToken()
	if err := e.st.RotateClient(t.Context(), "alpha", hash, prefix, "test"); err != nil {
		t.Fatal(err)
	}
	if rec := e.do(t, h, "Bearer "+e.token, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("old token after rotate: %d", rec.Code)
	}
	if rec := e.do(t, h, "Bearer "+newToken, ""); rec.Code != http.StatusOK {
		t.Errorf("new token: %d", rec.Code)
	}
	if err := e.st.RevokeClient(t.Context(), "alpha", "test"); err != nil {
		t.Fatal(err)
	}
	if rec := e.do(t, h, "Bearer "+newToken, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("revoked token: %d", rec.Code)
	}
}

func TestFailuresAreThrottledPerAddress(t *testing.T) {
	e := newEnv(t, Options{})
	h := e.a.Middleware(echoBot)
	for i := range 10 {
		if rec := e.do(t, h, "Bearer nope", "198.51.100.7:1234"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i, rec.Code)
		}
	}
	// Invalid tokens are refused from this address now, the right one is not.
	if rec := e.do(t, h, "Bearer nope", "198.51.100.7:1234"); rec.Code != http.StatusTooManyRequests {
		t.Errorf("11th attempt: %d, want 429", rec.Code)
	}
	if rec := e.do(t, h, "Bearer "+e.token, "198.51.100.7:1234"); rec.Code != http.StatusOK {
		t.Errorf("valid token while blocked: %d, want 200", rec.Code)
	}
	if rec := e.do(t, h, "Bearer nope", "198.51.100.8:1234"); rec.Code != http.StatusUnauthorized {
		t.Errorf("other address, invalid token: %d, want 401", rec.Code)
	}
	if rec := e.do(t, h, "Bearer "+e.token, "198.51.100.8:1234"); rec.Code != http.StatusOK {
		t.Errorf("other address: %d", rec.Code)
	}
	e.clk.Advance(15 * time.Minute)
	if rec := e.do(t, h, "Bearer nope", "198.51.100.7:1234"); rec.Code != http.StatusUnauthorized {
		t.Errorf("invalid token after the window: %d, want 401", rec.Code)
	}
	if rec := e.do(t, h, "Bearer "+e.token, "198.51.100.7:1234"); rec.Code != http.StatusOK {
		t.Errorf("after the window: %d", rec.Code)
	}
}

func TestClientIPAndTrustedProxies(t *testing.T) {
	trusted, err := ParsePrefixes("10.0.0.0/8, 192.168.1.5")
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, Options{TrustedProxies: trusted})
	ip := func(remote string, xff ...string) string {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		req.RemoteAddr = remote
		for _, x := range xff {
			req.Header.Add("X-Forwarded-For", x)
		}
		return e.a.ClientIP(req).String()
	}
	for _, tc := range []struct{ got, want string }{
		{ip("203.0.113.9:1", "1.2.3.4"), "203.0.113.9"},             // untrusted peer: header ignored
		{ip("10.1.1.1:1", "1.2.3.4"), "1.2.3.4"},                    // trusted proxy
		{ip("10.1.1.1:1", "6.6.6.6, 1.2.3.4, 10.2.2.2"), "1.2.3.4"}, // right-most untrusted hop
		{ip("192.168.1.5:1", "6.6.6.6", "1.2.3.4"), "1.2.3.4"},      // several header lines
		{ip("10.1.1.1:1", "garbage"), "10.1.1.1"},                   // unparsable: the proxy itself
		{ip("[::ffff:10.1.1.1]:1", "1.2.3.4"), "1.2.3.4"},           // IPv4-mapped peer
	} {
		if tc.got != tc.want {
			t.Errorf("ClientIP = %s, want %s", tc.got, tc.want)
		}
	}
	if _, err := ParsePrefixes("10.0.0.0/33"); err == nil {
		t.Error("ParsePrefixes(invalid) error = nil")
	}
	// Failures behind a trusted proxy count for the real client.
	h := e.a.Middleware(echoBot)
	for range 10 {
		e.do(t, h, "Bearer nope", "10.1.1.1:1", "1.2.3.4")
	}
	if rec := e.do(t, h, "Bearer "+e.token, "10.1.1.1:1", "5.6.7.8"); rec.Code != http.StatusOK {
		t.Errorf("other client behind the proxy: %d", rec.Code)
	}
	if rec := e.do(t, h, "Bearer nope", "10.1.1.1:1", "1.2.3.4"); rec.Code != http.StatusTooManyRequests {
		t.Errorf("throttled client behind the proxy: %d", rec.Code)
	}
	if rec := e.do(t, h, "Bearer "+e.token, "10.1.1.1:1", "1.2.3.4"); rec.Code != http.StatusOK {
		t.Errorf("valid token of the throttled client: %d, want 200", rec.Code)
	}
	if rec := e.do(t, h, "Bearer nope", "10.1.1.1:1", "5.6.7.8"); rec.Code != http.StatusUnauthorized {
		t.Errorf("other client behind the proxy, invalid token: %d, want 401", rec.Code)
	}
}

func TestPerBotRateAndConcurrency(t *testing.T) {
	e := newEnv(t, Options{Rate: 1, Burst: 2})
	h := e.a.Middleware(echoBot)
	codes := []int{}
	for range 3 {
		codes = append(codes, e.do(t, h, "Bearer "+e.token, "").Code)
	}
	if codes[0] != 200 || codes[1] != 200 || codes[2] != http.StatusTooManyRequests {
		t.Errorf("codes = %v, want 200 200 429", codes)
	}
	e.clk.Advance(time.Second)
	if rec := e.do(t, h, "Bearer "+e.token, ""); rec.Code != http.StatusOK {
		t.Errorf("after refill: %d", rec.Code)
	}

	c := newEnv(t, Options{MaxConcurrent: 1})
	entered, unblock := make(chan struct{}), make(chan struct{})
	slow := c.a.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		entered <- struct{}{}
		<-unblock
	}))
	done := make(chan int)
	go func() { done <- c.do(t, slow, "Bearer "+c.token, "").Code }()
	<-entered
	if rec := c.do(t, slow, "Bearer "+c.token, ""); rec.Code != http.StatusTooManyRequests {
		t.Errorf("second concurrent request: %d, want 429", rec.Code)
	}
	close(unblock)
	if code := <-done; code != http.StatusOK {
		t.Errorf("first request: %d", code)
	}
	go func() { <-entered }()
	if rec := c.do(t, slow, "Bearer "+c.token, ""); rec.Code != http.StatusOK {
		t.Errorf("after release: %d", rec.Code)
	}
}

func TestCreateClientTwice(t *testing.T) {
	e := newEnv(t, Options{})
	_, hash, prefix := NewToken()
	if err := e.st.CreateClient(t.Context(), "alpha", hash, prefix, "test"); err == nil {
		t.Error("second create of an active bot succeeded")
	}
	if err := e.st.RevokeClient(t.Context(), "alpha", "test"); err != nil {
		t.Fatal(err)
	}
	if err := e.st.CreateClient(t.Context(), "alpha", hash, prefix, "test"); err != nil {
		t.Errorf("create after revoke: %v", err)
	}
	if err := e.st.RevokeClient(t.Context(), "nobody", "test"); err == nil {
		t.Error("revoke of an unknown bot succeeded")
	}
}

// countingClients counts TouchClient calls and can fail the lookup.
type countingClients struct {
	Clients
	mu      sync.Mutex
	touches int
	fail    error
}

func (c *countingClients) ClientsByPrefix(ctx context.Context, prefix string) ([]store.Client, error) {
	if c.fail != nil {
		return nil, c.fail
	}
	return c.Clients.ClientsByPrefix(ctx, prefix)
}

func (c *countingClients) TouchClient(ctx context.Context, name string) error {
	c.mu.Lock()
	c.touches++
	c.mu.Unlock()
	return c.Clients.TouchClient(ctx, name)
}

func TestLastUseIsWrittenOncePerMinute(t *testing.T) {
	e := newEnv(t, Options{})
	cc := &countingClients{Clients: e.st}
	a := New(Options{Clients: cc, Clock: e.clk})
	h := a.Middleware(echoBot)
	for range 3 {
		if rec := e.do(t, h, "Bearer "+e.token, "192.0.2.1:1"); rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
	}
	if cc.touches != 1 {
		t.Errorf("touches after 3 requests in one minute = %d, want 1", cc.touches)
	}
	e.clk.Advance(time.Minute)
	e.do(t, h, "Bearer "+e.token, "192.0.2.1:1")
	if cc.touches != 2 {
		t.Errorf("touches after a minute = %d, want 2", cc.touches)
	}
}

func TestStoreFailureIs503AndNoFailedAttempt(t *testing.T) {
	e := newEnv(t, Options{})
	cc := &countingClients{Clients: e.st, fail: errors.New("disk gone")}
	a := New(Options{Clients: cc, Clock: e.clk, MaxFailures: 1})
	h := a.Middleware(echoBot)
	for range 2 {
		if rec := e.do(t, h, "Bearer "+e.token, "192.0.2.1:1"); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("status with a failing store = %d, want 503", rec.Code)
		}
	}
}

func TestIPv6FailuresAreThrottledPerNetwork(t *testing.T) {
	e := newEnv(t, Options{})
	h := e.a.Middleware(echoBot)
	// One host with a /64 can use any address in it: all count together.
	for i := range 10 {
		remote := fmt.Sprintf("[2001:db8:1:2::%x]:1234", i+1)
		if rec := e.do(t, h, "Bearer nope", remote); rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i, rec.Code)
		}
	}
	if rec := e.do(t, h, "Bearer nope", "[2001:db8:1:2:ffff::99]:1234"); rec.Code != http.StatusTooManyRequests {
		t.Errorf("fresh address in the same /64: %d, want 429", rec.Code)
	}
	if rec := e.do(t, h, "Bearer "+e.token, "[2001:db8:1:2:ffff::99]:1234"); rec.Code != http.StatusOK {
		t.Errorf("valid token in the blocked /64: %d, want 200", rec.Code)
	}
	if rec := e.do(t, h, "Bearer nope", "[2001:db8:1:3::1]:1234"); rec.Code != http.StatusUnauthorized {
		t.Errorf("other /64, invalid token: %d, want 401", rec.Code)
	}
	if rec := e.do(t, h, "Bearer "+e.token, "[2001:db8:1:3::1]:1234"); rec.Code != http.StatusOK {
		t.Errorf("other /64: %d, want 200", rec.Code)
	}
}

func TestValidTokenDuringBlock(t *testing.T) {
	e := newEnv(t, Options{})
	h := e.a.Middleware(echoBot)
	const a, other = "198.51.100.7:1234", "198.51.100.8:1234"
	code := func(header, remote string) int { return e.do(t, h, header, remote).Code }
	for i := range 10 {
		if got := code("Bearer nope", a); got != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d, want 401", i+1, got)
		}
	}
	if got := code("Bearer nope", a); got != http.StatusTooManyRequests {
		t.Errorf("invalid token while blocked: %d, want 429", got)
	}
	if rec := e.do(t, h, "Bearer "+e.token, a); rec.Code != http.StatusOK || rec.Body.String() != "alpha" {
		t.Errorf("valid token while blocked: %d %q, want 200 alpha", rec.Code, rec.Body.String())
	}
	if got := code("Bearer nope", a); got != http.StatusTooManyRequests {
		t.Errorf("invalid token after a valid one: %d, want 429", got)
	}
	if got := code("Bearer nope", other); got != http.StatusUnauthorized {
		t.Errorf("other address: %d, want 401", got)
	}
	if got := code("Bearer "+e.token, other); got != http.StatusOK {
		t.Errorf("other address, valid token: %d, want 200", got)
	}

	// Invalid tokens during the block neither extend it nor add log lines.
	e.clk.Advance(14 * time.Minute)
	for range 20 {
		if got := code("Bearer nope", a); got != http.StatusTooManyRequests {
			t.Fatalf("invalid token after 14 minutes: %d, want 429", got)
		}
	}
	if n := strings.Count(e.logs.String(), "authentication failure from 198.51.100.7"); n != 10 {
		t.Errorf("failure lines of the blocked address = %d, want 10", n)
	}

	// A failing token store answers 503, blocked or not.
	cc := &countingClients{Clients: e.st}
	b := New(Options{Clients: cc, Clock: e.clk, MaxFailures: 1})
	bh := b.Middleware(echoBot)
	e.do(t, bh, "Bearer nope", a)
	cc.fail = errors.New("disk gone")
	if rec := e.do(t, bh, "Bearer "+e.token, a); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("failing store while blocked: %d, want 503", rec.Code)
	}

	e.clk.Advance(time.Minute)
	if got := code("Bearer nope", a); got != http.StatusUnauthorized {
		t.Errorf("invalid token 15 minutes after the 10th failure: %d, want 401", got)
	}
}

func TestForwardedHeaderWarning(t *testing.T) {
	trusted, err := ParsePrefixes("10.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, Options{TrustedProxies: trusted})
	request := func(remote string, xff ...string) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		req.RemoteAddr = remote
		for _, x := range xff {
			req.Header.Add("X-Forwarded-For", x)
		}
		if got := e.a.ClientIP(req); !got.IsValid() {
			t.Fatalf("ClientIP(%s) is invalid", remote)
		}
	}
	request("10.1.1.1:1", "192.0.2.55") // trusted proxy
	request("203.0.113.9:1")            // no header
	request("203.0.113.9:1", "")        // empty header
	if logs := e.logs.String(); logs != "" {
		t.Fatalf("warning without cause: %s", logs)
	}
	for range 3 {
		request("203.0.113.9:1", "192.0.2.66")
	}
	request("203.0.113.10:1", "192.0.2.66")
	logs := e.logs.String()
	if n := strings.Count(logs, "MCPORTAL_TRUSTED_PROXIES"); n != 1 {
		t.Fatalf("warnings = %d, want 1: %s", n, logs)
	}
	if !strings.Contains(logs, `"level":"WARN"`) || !strings.Contains(logs, `"remote":"203.0.113.9"`) {
		t.Errorf("warning without level or peer address: %s", logs)
	}
	if strings.Contains(logs, "192.0.2.66") {
		t.Errorf("header value in the log: %s", logs)
	}
}

// FuzzClientIP: whatever a client puts into X-Forwarded-For or RemoteAddr, the
// address is never invented by an untrusted peer, and a trusted proxy's
// right-most untrusted hop cannot be overridden by what stands left of it.
func FuzzClientIP(f *testing.F) {
	f.Add("203.0.113.9:4000", "198.51.100.7", "10.0.0.0/8")
	f.Add("10.0.0.2:4000", "198.51.100.7, 10.0.0.9", "10.0.0.0/8")
	f.Add("10.0.0.2:4000", "1.1.1.1, 198.51.100.7", "10.0.0.0/8")
	f.Add("10.0.0.2:4000", "garbage, 198.51.100.7", "10.0.0.0/8")
	f.Add("10.0.0.2:4000", "198.51.100.7, garbage", "10.0.0.0/8")
	f.Add("[fe80::1%eth0]:4000", "::1", "::/0")
	f.Add("[::ffff:10.0.0.2]:4000", "::ffff:203.0.113.9", "10.0.0.0/8")
	f.Add("10.0.0.2", "", "10.0.0.0/8")
	f.Add("not an address", "1.2.3.4", "10.0.0.0/8")
	f.Add("10.0.0.2:4000", strings.Repeat("10.0.0.1, ", 500)+"198.51.100.7", "10.0.0.0/8")
	f.Fuzz(func(t *testing.T, remote, xff, trusted string) {
		prefixes, err := ParsePrefixes(trusted)
		if err != nil {
			return
		}
		a := New(Options{TrustedProxies: prefixes})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		req.RemoteAddr = remote
		req.Header.Set("X-Forwarded-For", xff)
		got := a.ClientIP(req)

		host, _, err := net.SplitHostPort(remote)
		if err != nil {
			host = remote
		}
		peer, perr := netip.ParseAddr(host)
		if perr != nil {
			if got.IsValid() {
				t.Errorf("ClientIP() = %v for the unparsable peer %q", got, remote)
			}
			return
		}
		peer = peer.Unmap()
		if !a.trusted(peer) {
			if got != peer {
				t.Errorf("ClientIP() = %v for the untrusted peer %v, want the peer (X-Forwarded-For %q)", got, peer, xff)
			}
			return
		}
		// Trusted peer: the right-most hop decides when it parses and is untrusted.
		hops := strings.Split(xff, ",")
		if hop, err := netip.ParseAddr(strings.TrimSpace(hops[len(hops)-1])); err == nil {
			if hop = hop.Unmap(); !a.trusted(hop) && got != hop {
				t.Errorf("ClientIP() = %v, want the right-most untrusted hop %v", got, hop)
			}
		}
		if !got.IsValid() {
			t.Errorf("ClientIP() invalid for the trusted peer %v", peer)
		}
	})
}

// FuzzThrottleKey: IPv6 clients are counted per /64 and the key is stable.
func FuzzThrottleKey(f *testing.F) {
	for _, s := range []string{"203.0.113.9", "2001:db8::1", "2001:db8:0:1:ffff::1", "::ffff:1.2.3.4", "fe80::1%eth0", "::"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		addr, err := netip.ParseAddr(s)
		if err != nil {
			return
		}
		key := ThrottleKey(addr)
		if again := ThrottleKey(key); again != key {
			t.Errorf("ThrottleKey is not idempotent: %v -> %v -> %v", addr, key, again)
		}
		if addr.Is6() && !addr.Is4In6() {
			if p, _ := netip.PrefixFrom(addr, 64).Addr().Prefix(64); !p.Contains(key) || key != p.Addr() {
				t.Errorf("ThrottleKey(%v) = %v, want the /64 base %v", addr, key, p.Addr())
			}
		} else if key != addr {
			t.Errorf("ThrottleKey(%v) = %v, want the address itself", addr, key)
		}
	})
}

func TestParseToken(t *testing.T) {
	good, wantHash, wantPrefix := NewToken()
	tests := []struct {
		name    string
		token   string
		wantErr bool
	}{
		{name: "a token of NewToken", token: good},
		{name: "empty", token: "", wantErr: true},
		{name: "no prefix", token: strings.Repeat("A", 47), wantErr: true},
		{name: "too short", token: good[:len(good)-1], wantErr: true},
		{name: "too long", token: good + "A", wantErr: true},
		{name: "characters outside base64url", token: "mcp_" + strings.Repeat("+", 43), wantErr: true},
		{name: "padding", token: "mcp_" + strings.Repeat("A", 42) + "=", wantErr: true},
		{name: "with a trailing newline", token: good + "\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hash, prefix, err := ParseToken(tt.token)
			if gotErr := err != nil; gotErr != tt.wantErr {
				t.Fatalf("ParseToken(%q) error = %v, want error: %t", tt.token, err, tt.wantErr)
			}
			if tt.wantErr {
				if !errors.Is(err, ErrBadTokenFormat) || strings.Contains(err.Error(), tt.token) && tt.token != "" {
					t.Errorf("ParseToken(%q) error = %q, want ErrBadTokenFormat without the token", tt.token, err)
				}
				return
			}
			if hash != wantHash || prefix != wantPrefix {
				t.Errorf("ParseToken(token of NewToken) = %q, %q, want the values of NewToken", hash, prefix)
			}
		})
	}
}

func TestValidatePassword(t *testing.T) {
	tests := []struct {
		name string
		pw   string
		want error
	}{
		{name: "long enough", pw: "twelve chars", want: nil},
		{name: "too short", pw: "eleven char", want: ErrWeakPassword},
		{name: "empty", pw: "", want: ErrWeakPassword},
		{name: "too long", pw: strings.Repeat("x", maxPasswordLen+1), want: ErrWeakPassword},
		{name: "longest", pw: strings.Repeat("x", maxPasswordLen), want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ValidatePassword(tt.pw); !errors.Is(got, tt.want) {
				t.Errorf("ValidatePassword(%s) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}
