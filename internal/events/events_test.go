package events_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/approk"
	"github.com/WackEarl/mcportal/internal/events"
)

const secret = "0123456789abcdef-secret"

type hit struct {
	header http.Header
	body   []byte
}

// receiver is a webhook receiver of a test.
type receiver struct {
	*httptest.Server
	mu   sync.Mutex
	hits []hit
	// status answers the n-th request (0-based); default 200.
	status func(n int) int
}

func newReceiver(t *testing.T, status func(n int) int) *receiver {
	t.Helper()
	r := &receiver{status: status}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		n := len(r.hits)
		r.hits = append(r.hits, hit{req.Header.Clone(), body})
		r.mu.Unlock()
		code := http.StatusOK
		if r.status != nil {
			code = r.status(n)
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *receiver) got() []hit {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]hit(nil), r.hits...)
}

func (r *receiver) wait(t *testing.T, n int) []hit {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := r.got(); len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("receiver got %d requests, want %d", len(r.got()), n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

type results struct {
	mu sync.Mutex
	m  map[string]int
}

func (r *results) add(receiver, outcome string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m == nil {
		r.m = map[string]int{}
	}
	r.m[receiver+"/"+outcome]++
}

func (r *results) count(key string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.m[key]
}

func (r *results) wait(t *testing.T, key string, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for r.count(key) < n {
		if time.Now().After(deadline) {
			t.Fatalf("%s = %d, want %d", key, r.count(key), n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func fast(res *results) events.Options {
	return events.Options{Version: "test", Backoff: func(int) time.Duration { return time.Millisecond }, OnResult: res.add}
}

func start(t *testing.T, opts events.Options, rs ...events.Receiver) *events.Dispatcher {
	t.Helper()
	d := events.New(t.Context(), opts)
	d.SetReceivers(rs)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		d.Close(ctx)
	})
	return d
}

func rcv(name, url string) events.Receiver {
	return events.Receiver{Name: name, URL: url, Secret: secret, Timeout: 2 * time.Second, Retries: 3}
}

func TestDeliveryIsSigned(t *testing.T) {
	srv := newReceiver(t, nil)
	var res results
	d := start(t, fast(&res), rcv("ops", srv.URL))
	d.Emit(events.UnlockGranted, map[string]any{"bot": "alpha", "server": "mail", "kind": "window"})
	h := srv.wait(t, 1)[0]

	if !approk.Verify(secret, h.header.Get(events.HeaderSignature), h.body, time.Now()) {
		t.Errorf("the signature %q does not verify with the approk scheme", h.header.Get(events.HeaderSignature))
	}
	if approk.Verify("wrong-secret-0123456789", h.header.Get(events.HeaderSignature), h.body, time.Now()) {
		t.Error("the signature verifies with another secret")
	}
	if approk.Verify(secret, h.header.Get(events.HeaderSignature), append(slices.Clip(h.body), ' '), time.Now()) {
		t.Error("the signature verifies for a changed body")
	}
	var ev events.Event
	if err := json.Unmarshal(h.body, &ev); err != nil {
		t.Fatalf("body %q: %v", h.body, err)
	}
	if ev.Type != "unlock_granted" || ev.Data["bot"] != "alpha" || ev.Data["server"] != "mail" || !strings.HasPrefix(ev.ID, "evt_") || ev.CreatedAt.IsZero() {
		t.Errorf("event = %+v", ev)
	}
	for header, want := range map[string]string{
		events.HeaderEvent: "unlock_granted", events.HeaderDelivery: ev.ID,
		"Content-Type": "application/json", "User-Agent": "mcportal/test",
	} {
		if got := h.header.Get(header); got != want {
			t.Errorf("header %s = %q, want %q", header, got, want)
		}
	}
	res.wait(t, "ops/delivered", 1)
}

func TestSignMatchesApprk(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	body := []byte(`{"a":1}`)
	if got, want := events.Sign(secret, at, body), approk.Sign(secret, at, body); got != want {
		t.Errorf("Sign() = %q, approk.Sign() = %q; the schemes must be identical", got, want)
	}
}

func TestTypeFilter(t *testing.T) {
	srv := newReceiver(t, nil)
	var res results
	r := rcv("ops", srv.URL)
	r.Types = []string{events.ServerDown}
	d := start(t, fast(&res), r)
	d.Emit(events.ServerUp, map[string]any{"server": "a"})
	d.Emit(events.UnlockGranted, map[string]any{"server": "a"})
	d.Emit(events.ServerDown, map[string]any{"server": "a"})
	hits := srv.wait(t, 1)
	time.Sleep(50 * time.Millisecond)
	if got := srv.got(); len(got) != 1 || got[0].header.Get(events.HeaderEvent) != "server_down" {
		t.Errorf("receiver got %d requests (%v first), want only server_down", len(got), hits[0].header.Get(events.HeaderEvent))
	}
}

func TestRetries(t *testing.T) {
	t.Run("recovers", func(t *testing.T) {
		srv := newReceiver(t, func(n int) int {
			if n < 2 {
				return http.StatusInternalServerError
			}
			return http.StatusOK
		})
		var res results
		d := start(t, fast(&res), rcv("ops", srv.URL))
		d.Emit(events.ServerDown, map[string]any{"server": "a"})
		res.wait(t, "ops/delivered", 1)
		hits := srv.got()
		if len(hits) != 3 {
			t.Fatalf("attempts = %d, want 3", len(hits))
		}
		for _, h := range hits {
			if h.header.Get(events.HeaderDelivery) != hits[0].header.Get(events.HeaderDelivery) || !bytes.Equal(h.body, hits[0].body) {
				t.Error("a retry must repeat the same event")
			}
			if !approk.Verify(secret, h.header.Get(events.HeaderSignature), h.body, time.Now()) {
				t.Error("a retry carries no valid signature")
			}
		}
		if res.count("ops/failed") != 0 {
			t.Error("a delivered event was also counted as failed")
		}
	})
	t.Run("bounded", func(t *testing.T) {
		srv := newReceiver(t, func(int) int { return http.StatusBadGateway })
		var res results
		r := rcv("ops", srv.URL)
		r.Retries = 2
		d := start(t, fast(&res), r)
		d.Emit(events.ServerDown, map[string]any{"server": "a"})
		res.wait(t, "ops/failed", 1)
		time.Sleep(50 * time.Millisecond)
		if n := len(srv.got()); n != 3 {
			t.Errorf("attempts = %d, want 3 (first try and 2 retries)", n)
		}
	})
	t.Run("no retries", func(t *testing.T) {
		srv := newReceiver(t, func(int) int { return http.StatusServiceUnavailable })
		var res results
		r := rcv("ops", srv.URL)
		r.Retries = 0
		d := start(t, fast(&res), r)
		d.Emit(events.ServerDown, nil)
		res.wait(t, "ops/failed", 1)
		if n := len(srv.got()); n != 1 {
			t.Errorf("attempts = %d, want 1", n)
		}
	})
	for _, code := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone} {
		t.Run("permanent "+http.StatusText(code), func(t *testing.T) {
			srv := newReceiver(t, func(int) int { return code })
			var res results
			d := start(t, fast(&res), rcv("ops", srv.URL))
			d.Emit(events.ServerDown, nil)
			res.wait(t, "ops/failed", 1)
			if n := len(srv.got()); n != 1 {
				t.Errorf("attempts = %d, want 1: %d is not worth repeating", n, code)
			}
		})
	}
	for _, code := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests} {
		t.Run("retried "+http.StatusText(code), func(t *testing.T) {
			srv := newReceiver(t, func(n int) int {
				if n == 0 {
					return code
				}
				return http.StatusNoContent
			})
			var res results
			d := start(t, fast(&res), rcv("ops", srv.URL))
			d.Emit(events.ServerDown, nil)
			res.wait(t, "ops/delivered", 1)
		})
	}
}

func TestTimeout(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer slow.Close()
	defer close(release)
	var res results
	r := rcv("ops", slow.URL)
	r.Timeout, r.Retries = 50*time.Millisecond, 1
	d := start(t, fast(&res), r)
	begin := time.Now()
	d.Emit(events.ServerDown, nil)
	if took := time.Since(begin); took > 20*time.Millisecond {
		t.Errorf("Emit took %v", took)
	}
	res.wait(t, "ops/failed", 1)
	if took := time.Since(begin); took > 2*time.Second {
		t.Errorf("giving up took %v, want about 2 timeouts", took)
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	other := newReceiver(t, nil)
	redirecting := newReceiver(t, func(int) int { return http.StatusTemporaryRedirect })
	redirecting.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	})
	var res results
	d := start(t, fast(&res), rcv("ops", redirecting.URL))
	d.Emit(events.ServerDown, nil)
	res.wait(t, "ops/failed", 1)
	time.Sleep(50 * time.Millisecond)
	if n := len(other.got()); n != 0 {
		t.Errorf("the redirect target got %d requests, want 0 (body and signature must not travel on)", n)
	}
}

// A receiver that never answers must not slow Emit down, and the queue is
// bounded.
func TestEmitNeverBlocks(t *testing.T) {
	release := make(chan struct{})
	var started atomic.Int32
	stuck := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		started.Add(1)
		<-release
	}))
	defer stuck.Close()
	var res results
	r := rcv("stuck", stuck.URL)
	r.Timeout = time.Minute
	d := events.New(t.Context(), fast(&res))
	d.SetReceivers([]events.Receiver{r})
	defer func() {
		close(release)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		d.Close(ctx)
	}()

	const total = 2000
	begin := time.Now()
	for i := range total {
		d.Emit(events.ServerDown, map[string]any{"n": i})
	}
	if took := time.Since(begin); took > time.Second {
		t.Errorf("%d Emit calls took %v with a stuck receiver", total, took)
	}
	// One event is in flight, QueueSize wait; everything else is dropped.
	dropped := res.count("stuck/dropped")
	if dropped < total-events.QueueSize-2 || dropped > total {
		t.Errorf("dropped = %d, want about %d", dropped, total-events.QueueSize-1)
	}
}

func TestSetReceivers(t *testing.T) {
	a, b := newReceiver(t, nil), newReceiver(t, nil)
	var res results
	d := start(t, fast(&res), rcv("a", a.URL))
	d.Emit(events.ServerUp, nil)
	a.wait(t, 1)

	// Added.
	d.SetReceivers([]events.Receiver{rcv("a", a.URL), rcv("b", b.URL)})
	d.Emit(events.ServerUp, nil)
	a.wait(t, 2)
	b.wait(t, 1)

	// Changed secret: the next delivery uses it.
	changed := rcv("b", b.URL)
	changed.Secret = "another-secret-0123456789"
	d.SetReceivers([]events.Receiver{rcv("a", a.URL), changed})
	d.Emit(events.ServerUp, nil)
	h := b.wait(t, 2)[1]
	if !approk.Verify(changed.Secret, h.header.Get(events.HeaderSignature), h.body, time.Now()) {
		t.Error("the changed receiver still signs with the old secret")
	}

	// Removed: gets nothing any more.
	d.SetReceivers([]events.Receiver{rcv("a", a.URL)})
	d.Emit(events.ServerUp, nil)
	a.wait(t, 4)
	time.Sleep(50 * time.Millisecond)
	if n := len(b.got()); n != 2 {
		t.Errorf("removed receiver got %d requests, want 2", n)
	}

	// None at all: Emit is a no-op.
	d.SetReceivers(nil)
	d.Emit(events.ServerUp, nil)
}

func TestCloseDeliversWhatIsQueued(t *testing.T) {
	var count atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		time.Sleep(5 * time.Millisecond)
		count.Add(1)
	}))
	defer slow.Close()
	var res results
	d := events.New(t.Context(), fast(&res))
	d.SetReceivers([]events.Receiver{rcv("ops", slow.URL)})
	for range 20 {
		d.Emit(events.ServerDown, nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d.Close(ctx)
	if n := count.Load(); n != 20 {
		t.Errorf("delivered %d of 20 before Close returned", n)
	}
	d.Close(ctx) // idempotent
	d.Emit(events.ServerDown, nil)
	d.SetReceivers([]events.Receiver{rcv("ops", slow.URL)}) // no panic, no effect
}

func TestCloseGivesUp(t *testing.T) {
	release := make(chan struct{})
	stuck := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer stuck.Close()
	defer close(release)
	d := events.New(t.Context(), events.Options{})
	r := rcv("ops", stuck.URL)
	r.Timeout = time.Minute
	d.SetReceivers([]events.Receiver{r})
	d.Emit(events.ServerDown, nil)
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	begin := time.Now()
	d.Close(ctx)
	if took := time.Since(begin); took > 3*time.Second {
		t.Errorf("Close took %v with a stuck receiver and a 100 ms budget", took)
	}
}

// URLs may carry tokens and secrets sign the requests; none of that may end
// up in a log line.
func TestLogsDoNotLeakURLOrSecret(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	log := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	}), &slog.HandlerOptions{Level: slog.LevelDebug}))
	srv := newReceiver(t, func(int) int { return http.StatusInternalServerError })
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL + "/hook?token=URLTOKEN123"
	dead.Close()
	var res results
	opts := fast(&res)
	opts.Logger = log
	r1 := rcv("failing", srv.URL+"/hook?token=URLTOKEN123")
	r1.Retries = 1
	r2 := rcv("dead", deadURL)
	r2.Retries = 1
	d := start(t, opts, r1, r2)
	d.Emit(events.ServerDown, nil)
	res.wait(t, "failing/failed", 1)
	res.wait(t, "dead/failed", 1)
	mu.Lock()
	logs := buf.String()
	mu.Unlock()
	if !strings.Contains(logs, "failing") || !strings.Contains(logs, "dead") {
		t.Fatalf("the failures are not logged:\n%s", logs)
	}
	for _, leak := range []string{"URLTOKEN123", secret, "127.0.0.1", "token="} {
		if strings.Contains(logs, leak) {
			t.Errorf("log contains %q:\n%s", leak, logs)
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestPayloadsStaySmall(t *testing.T) {
	srv := newReceiver(t, nil)
	var res results
	d := start(t, fast(&res), rcv("ops", srv.URL))
	d.Emit(events.ServerUp, map[string]any{"server": "a"})
	h := srv.wait(t, 1)[0]
	var raw map[string]any
	if err := json.Unmarshal(h.body, &raw); err != nil {
		t.Fatal(err)
	}
	if len(raw) != 4 || raw["id"] == nil || raw["type"] == nil || raw["created_at"] == nil || raw["data"] == nil {
		t.Errorf("envelope = %v, want exactly id, type, created_at, data", raw)
	}
}

// The header is the Stripe-style scheme that webhook routines of bots accept:
// "t=<unix>,v1=<hex HMAC-SHA256(secret, t + "." + body)>". The vector was
// computed outside of this code (openssl dgst -sha256 -hmac), so a change of
// the format, the separator or the encoding fails here.
func TestSignKnownVector(t *testing.T) {
	const (
		key  = "whsec_0123456789abcdef"
		body = `{"id":"evt_0123456789abcdef","type":"unlock_granted","created_at":"2027-01-15T08:00:00Z","data":{"bot":"alpha","server":"mail","kind":"window","via":"approk","expires_at":"2027-01-15T08:10:00Z"}}`
		want = "t=1800000000,v1=763159eb580d95b681e2834eb6539ad1379eafc4975d4357c1fe9cc5bfd2a539"
	)
	if got := events.Sign(key, time.Unix(1_800_000_000, 0), []byte(body)); got != want {
		t.Errorf("Sign(%q, 1800000000, body) = %q, want %q", key, got, want)
	}
}

// A delivery verifies with a receiver written like a Stripe-style webhook
// check, without the approk package: split the header, HMAC "t.body", compare
// in constant time, refuse a timestamp that is too old.
func TestDeliveryVerifiesStripeStyle(t *testing.T) {
	srv := newReceiver(t, nil)
	var res results
	d := start(t, fast(&res), rcv("bot", srv.URL))
	d.Emit(events.UnlockGranted, map[string]any{"bot": "alpha", "server": "mail", "kind": "window", "via": "approk"})
	h := srv.wait(t, 1)[0]

	var ts, sig string
	for part := range strings.SplitSeq(h.header.Get(events.HeaderSignature), ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			t.Fatalf("signature part %q has no '='", part)
		}
		switch k {
		case "t":
			ts = v
		case "v1":
			sig = v
		}
	}
	unix, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || ts == "" || sig == "" {
		t.Fatalf("signature header %q lacks t or v1", h.header.Get(events.HeaderSignature))
	}
	if age := time.Since(time.Unix(unix, 0)); age < -time.Minute || age > 5*time.Minute {
		t.Errorf("timestamp is %v old, want within the 5 minute window", age)
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + "." + string(h.body)))
	if want := hex.EncodeToString(m.Sum(nil)); !hmac.Equal([]byte(sig), []byte(want)) {
		t.Errorf("v1 = %q, want %q", sig, want)
	}
}

func TestReceiverFilters(t *testing.T) {
	granted := func(bot, server string) map[string]any {
		return map[string]any{"bot": bot, "server": server, "kind": "window", "via": "approk"}
	}
	type emitted struct {
		typ  string
		data map[string]any
	}
	down := emitted{events.ServerDown, map[string]any{"server": "mail", "status": "down", "previous": "up"}}
	grantAlphaMail := emitted{events.UnlockGranted, granted("alpha", "mail")}
	grantAlphaFiles := emitted{events.UnlockGranted, granted("alpha", "files")}
	grantBetaMail := emitted{events.UnlockGranted, granted("beta", "mail")}
	expiredAlphaMail := emitted{events.UnlockExpired, map[string]any{"bot": "alpha", "server": "mail", "kind": "window"}}
	all := []emitted{down, grantAlphaMail, grantAlphaFiles, grantBetaMail, expiredAlphaMail}

	for _, tc := range []struct {
		name string
		r    events.Receiver
		want []emitted
	}{
		{"no filter takes everything", events.Receiver{}, all},
		{"bots takes only that bot, and no server event", events.Receiver{Bots: []string{"alpha"}}, []emitted{grantAlphaMail, grantAlphaFiles, expiredAlphaMail}},
		{"bots lists several", events.Receiver{Bots: []string{"alpha", "beta"}}, []emitted{grantAlphaMail, grantAlphaFiles, grantBetaMail, expiredAlphaMail}},
		{"bots is exact, not a prefix", events.Receiver{Bots: []string{"alph"}}, nil},
		{"unknown bot gets nothing", events.Receiver{Bots: []string{"gamma"}}, nil},
		{"servers takes server events and unlocks of that server", events.Receiver{Servers: []string{"mail"}}, []emitted{down, grantAlphaMail, grantBetaMail, expiredAlphaMail}},
		{"servers is exact", events.Receiver{Servers: []string{"mai"}}, nil},
		{"bots and servers must both match", events.Receiver{Bots: []string{"alpha"}, Servers: []string{"files"}}, []emitted{grantAlphaFiles}},
		{"type and bot must both match", events.Receiver{Types: []string{events.UnlockGranted}, Bots: []string{"alpha"}}, []emitted{grantAlphaMail, grantAlphaFiles}},
		{"type and server must both match", events.Receiver{Types: []string{events.ServerDown, events.UnlockExpired}, Servers: []string{"mail"}}, []emitted{down, expiredAlphaMail}},
		{"bots with a server-only type matches nothing", events.Receiver{Types: []string{events.ServerDown}, Bots: []string{"alpha"}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newReceiver(t, nil)
			var res results
			r := rcv("bot", srv.URL)
			r.Types, r.Bots, r.Servers = tc.r.Types, tc.r.Bots, tc.r.Servers
			d := start(t, fast(&res), r)
			for _, e := range all {
				d.Emit(e.typ, e.data)
			}
			if len(tc.want) > 0 {
				srv.wait(t, len(tc.want))
			}
			// Nothing more may arrive after the expected deliveries.
			time.Sleep(50 * time.Millisecond)
			var got []string
			for _, h := range srv.got() {
				var ev events.Event
				if err := json.Unmarshal(h.body, &ev); err != nil {
					t.Fatal(err)
				}
				got = append(got, ev.Type+"/"+fmt.Sprint(ev.Data["bot"])+"/"+fmt.Sprint(ev.Data["server"]))
			}
			var want []string
			for _, e := range tc.want {
				want = append(want, e.typ+"/"+fmt.Sprint(e.data["bot"])+"/"+fmt.Sprint(e.data["server"]))
			}
			if !slices.Equal(got, want) {
				t.Errorf("filter %+v delivered %v, want %v", tc.r, got, want)
			}
			if n := res.count("bot/delivered"); n != len(tc.want) {
				t.Errorf("delivered count = %d, want %d", n, len(tc.want))
			}
		})
	}
}

// Two receivers with different bot filters each get only their own bot's
// unlock, and a change of a filter replaces the receiver (the reload path).
func TestReceiverFilterChangeAppliesOnSetReceivers(t *testing.T) {
	srv := newReceiver(t, nil)
	var res results
	r := rcv("bot", srv.URL)
	r.Bots = []string{"alpha"}
	d := start(t, fast(&res), r)

	d.Emit(events.UnlockGranted, map[string]any{"bot": "beta", "server": "mail"})
	r.Bots = []string{"beta"}
	d.SetReceivers([]events.Receiver{r})
	d.Emit(events.UnlockGranted, map[string]any{"bot": "alpha", "server": "mail"})
	d.Emit(events.UnlockGranted, map[string]any{"bot": "beta", "server": "mail"})
	h := srv.wait(t, 1)
	time.Sleep(50 * time.Millisecond)
	got := srv.got()
	if len(got) != 1 {
		t.Fatalf("receiver got %d requests (%s), want 1 for beta after the change", len(got), h[0].body)
	}
	if !strings.Contains(string(got[0].body), `"bot":"beta"`) {
		t.Errorf("body = %s, want the event of beta", got[0].body)
	}
}

func TestCarriesBot(t *testing.T) {
	for typ, want := range map[string]bool{
		events.ServerDown: false, events.ServerUp: false,
		events.UnlockGranted: true, events.UnlockExpired: true, events.UnlockRevoked: true,
	} {
		if got := events.CarriesBot(typ); got != want {
			t.Errorf("CarriesBot(%q) = %v, want %v", typ, got, want)
		}
	}
	if events.CarriesBot("nope") {
		t.Error("CarriesBot(\"nope\") = true, want false")
	}
}

func TestFixedHeaders(t *testing.T) {
	srv := newReceiver(t, nil)
	var res results
	r := rcv("wake", srv.URL)
	r.Headers = map[string]string{
		"Authorization": "Bearer HOOK-KEY-123",
		"X-Custom":      "1",
		// Even if a caller hands them over, the ones MCPortal sets win.
		"Content-Type":         "text/plain",
		events.HeaderSignature: "forged",
		events.HeaderEvent:     "forged",
	}
	d := start(t, fast(&res), r)
	d.Emit(events.UnlockGranted, map[string]any{"bot": "homey", "server": "mail"})
	h := srv.wait(t, 1)[0]

	for header, want := range map[string]string{
		"Authorization": "Bearer HOOK-KEY-123", "X-Custom": "1",
		events.HeaderEvent: "unlock_granted", "Content-Type": "application/json",
	} {
		if got := h.header.Get(header); got != want {
			t.Errorf("header %s = %q, want %q", header, got, want)
		}
	}
	// The signature header stays, and it is the real one.
	if !approk.Verify(secret, h.header.Get(events.HeaderSignature), h.body, time.Now()) {
		t.Errorf("the signature %q does not verify", h.header.Get(events.HeaderSignature))
	}
	res.wait(t, "wake/delivered", 1)

	// A receiver without headers sends none of them.
	other := newReceiver(t, nil)
	d.SetReceivers([]events.Receiver{rcv("plain", other.URL)})
	d.Emit(events.UnlockGranted, map[string]any{"bot": "homey", "server": "mail"})
	if got := other.wait(t, 1)[0].header.Get("Authorization"); got != "" {
		t.Errorf("Authorization = %q, want none", got)
	}
}

// The fixed headers are part of the receiver: a reload that changes them
// replaces it, and the next delivery carries the new value.
func TestFixedHeadersChangeAppliesOnSetReceivers(t *testing.T) {
	srv := newReceiver(t, nil)
	var res results
	r := rcv("wake", srv.URL)
	r.Headers = map[string]string{"Authorization": "Bearer old"}
	d := start(t, fast(&res), r)
	d.Emit(events.ServerUp, nil)
	if got := srv.wait(t, 1)[0].header.Get("Authorization"); got != "Bearer old" {
		t.Fatalf("Authorization = %q, want the old key", got)
	}

	r.Headers = map[string]string{"Authorization": "Bearer new"}
	d.SetReceivers([]events.Receiver{r})
	d.Emit(events.ServerUp, nil)
	if got := srv.wait(t, 2)[1].header.Get("Authorization"); got != "Bearer new" {
		t.Errorf("Authorization = %q, want the new key", got)
	}
}

// The values of the fixed headers are secrets: not in a log line when the
// delivery fails.
func TestLogsDoNotLeakHeaderValues(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	log := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	}), &slog.HandlerOptions{Level: slog.LevelDebug}))
	srv := newReceiver(t, func(int) int { return http.StatusUnauthorized })
	var res results
	opts := fast(&res)
	opts.Logger = log
	r := rcv("wake", srv.URL)
	r.Retries = 1
	r.Headers = map[string]string{"Authorization": "Bearer HEADERSECRET123"}
	d := start(t, opts, r)
	d.Emit(events.UnlockGranted, map[string]any{"bot": "homey", "server": "mail"})
	res.wait(t, "wake/failed", 1)
	mu.Lock()
	logs := buf.String()
	mu.Unlock()
	if !strings.Contains(logs, "wake") {
		t.Fatalf("the failure is not logged:\n%s", logs)
	}
	for _, leak := range []string{"HEADERSECRET123", "Bearer", "Authorization"} {
		if strings.Contains(logs, leak) {
			t.Errorf("log contains %q:\n%s", leak, logs)
		}
	}
}

// The dispatcher keeps its own copy of the headers: a caller that changes its
// map after SetReceivers neither changes what is sent nor races with it.
func TestFixedHeadersAreCopied(t *testing.T) {
	srv := newReceiver(t, nil)
	var res results
	r := rcv("wake", srv.URL)
	headers := map[string]string{"Authorization": "Bearer one"}
	r.Headers = headers
	d := start(t, fast(&res), r)
	headers["Authorization"] = "Bearer changed"
	headers["X-Added"] = "late"
	d.Emit(events.ServerUp, nil)
	got := srv.wait(t, 1)[0].header
	if got.Get("Authorization") != "Bearer one" || got.Get("X-Added") != "" {
		t.Errorf("headers sent = %v, want the ones given to the dispatcher", got)
	}
}
