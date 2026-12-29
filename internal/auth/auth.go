package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/store"
)

// Token format: "mcp_" + base64url (no padding) of 32 random bytes.
const (
	tokenPrefix = "mcp_"
	tokenLen    = len(tokenPrefix) + 43
	// lookupLen characters of the token are stored in clear for lookup and
	// display: "mcp_" plus 8 random characters (48 bits).
	lookupLen = len(tokenPrefix) + 8
)

// ErrInvalidToken means the token is malformed, unknown or revoked.
var ErrInvalidToken = errors.New("invalid token")

// NewToken returns a new token and the values to store: its SHA-256 (hex)
// and its lookup prefix. The token itself is never stored.
func NewToken() (token, hash, prefix string) {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails since Go 1.24
	token = tokenPrefix + base64.RawURLEncoding.EncodeToString(b)
	return token, HashToken(token), token[:lookupLen]
}

// ErrBadTokenFormat means a token has not the format NewToken produces.
var ErrBadTokenFormat = errors.New(`not a valid token: expected "mcp_" followed by 43 URL-safe base64 characters (32 random bytes)`)

// ParseToken checks the format of a token that was made outside MCPortal
// (for example "mcp_" plus base64url of 32 bytes from openssl) and returns
// the values to store, like NewToken. The error never contains the token.
func ParseToken(token string) (hash, prefix string, err error) {
	if len(token) != tokenLen || !strings.HasPrefix(token, tokenPrefix) {
		return "", "", ErrBadTokenFormat
	}
	if _, decErr := base64.RawURLEncoding.DecodeString(token[len(tokenPrefix):]); decErr != nil {
		return "", "", ErrBadTokenFormat
	}
	return HashToken(token), token[:lookupLen], nil
}

// HashToken returns the hex SHA-256 of a token.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Clients is what the authenticator needs from the store.
type Clients interface {
	ClientsByPrefix(ctx context.Context, prefix string) ([]store.Client, error)
	TouchClient(ctx context.Context, name string) error
}

// Options configure the Authenticator.
type Options struct {
	Clients Clients
	Clock   clock.Clock
	Logger  *slog.Logger
	// TrustedProxies: only requests from these networks may set the client
	// address with X-Forwarded-For.
	TrustedProxies []netip.Prefix
	// MaxFailures per address within FailureWindow; afterwards 429.
	MaxFailures   int           // 10
	FailureWindow time.Duration // 15 min
	// Rate (requests per second) and Burst per bot; Rate 0 means no limit.
	Rate  float64
	Burst int
	// MaxConcurrent requests per bot; 0 means no limit.
	MaxConcurrent int
}

// Authenticator checks Bearer tokens of bots, throttles failed attempts
// per address and limits each bot's request rate and concurrency.
type Authenticator struct {
	opts Options
	log  *slog.Logger

	mu       sync.Mutex
	failures map[netip.Addr][]time.Time
	limiters map[string]*rate.Limiter
	inflight map[string]int
	touched  map[string]time.Time

	// forwardedWarning limits the hint about a missing trusted proxy to one
	// line per process.
	forwardedWarning sync.Once
}

// New returns an Authenticator.
func New(opts Options) *Authenticator {
	if opts.Clock == nil {
		opts.Clock = clock.Real()
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.MaxFailures <= 0 {
		opts.MaxFailures = 10
	}
	if opts.FailureWindow <= 0 {
		opts.FailureWindow = 15 * time.Minute
	}
	return &Authenticator{
		opts: opts, log: opts.Logger,
		failures: map[netip.Addr][]time.Time{}, limiters: map[string]*rate.Limiter{},
		inflight: map[string]int{}, touched: map[string]time.Time{},
	}
}

// ClientIP returns the address of the client: the peer address, or for
// trusted proxies the right-most untrusted address of X-Forwarded-For.
func (a *Authenticator) ClientIP(r *http.Request) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	addr = addr.Unmap()
	if !a.trusted(addr) {
		if slices.ContainsFunc(r.Header.Values("X-Forwarded-For"), func(v string) bool { return v != "" }) {
			a.warnForwarded(addr)
		}
		return addr
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for _, raw := range slices.Backward(hops) {
		hop, err := netip.ParseAddr(strings.TrimSpace(raw))
		if err != nil {
			break
		}
		hop = hop.Unmap()
		if !a.trusted(hop) {
			return hop
		}
		addr = hop
	}
	return addr
}

// warnForwarded says once that X-Forwarded-For was ignored. The header value
// is not logged: the client chooses it.
func (a *Authenticator) warnForwarded(remote netip.Addr) {
	a.forwardedWarning.Do(func() {
		a.log.Warn("X-Forwarded-For from an address that is not a trusted proxy was ignored; only if this address is your reverse proxy, add it to MCPORTAL_TRUSTED_PROXIES", "remote", remote.String())
	})
}

func (a *Authenticator) trusted(addr netip.Addr) bool {
	for _, p := range a.opts.TrustedProxies {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// ThrottleKey is the address failures are counted for: IPv6 clients count
// per /64, because one host usually owns a whole /64 and could otherwise
// use a fresh address for every attempt.
func ThrottleKey(addr netip.Addr) netip.Addr {
	if addr.Is6() && !addr.Is4In6() {
		if p, err := addr.Prefix(64); err == nil {
			return p.Addr()
		}
	}
	return addr
}

// blocked reports whether addr has too many recent failures.
func (a *Authenticator) blocked(addr netip.Addr) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.recentFailures(addr)) >= a.opts.MaxFailures
}

// recentFailures prunes and returns the failures of addr. a.mu is held.
func (a *Authenticator) recentFailures(addr netip.Addr) []time.Time {
	cutoff := a.opts.Clock.Now().Add(-a.opts.FailureWindow)
	list := a.failures[addr]
	i := 0
	for i < len(list) && !list[i].After(cutoff) {
		i++
	}
	list = list[i:]
	if len(list) == 0 {
		delete(a.failures, addr)
		return nil
	}
	a.failures[addr] = list
	return list
}

// maxTrackedAddrs bounds the failure table against address floods.
const maxTrackedAddrs = 10000

func (a *Authenticator) fail(addr, ip netip.Addr) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.failures) >= maxTrackedAddrs {
		for k := range a.failures {
			a.recentFailures(k)
		}
	}
	if _, ok := a.failures[addr]; ok || len(a.failures) < maxTrackedAddrs {
		a.failures[addr] = append(a.recentFailures(addr), a.opts.Clock.Now())
	}
	// The fixed message format is for fail2ban; addr is a parsed netip.Addr,
	// so it cannot carry control characters.
	a.log.Warn("authentication failure from "+ip.String(), "ip", ip.String()) //nolint:gosec // G706: parsed IP address, see above
}

// Authenticate checks the Bearer token of r and returns the bot name.
// Failed attempts count against the client address. An address with too many
// of them gets errTooManyFailures for invalid tokens only: a valid token is
// always accepted, so that others behind the same address cannot lock a bot
// out.
func (a *Authenticator) Authenticate(ctx context.Context, r *http.Request) (string, error) {
	bot, err := a.check(ctx, r.Header.Get("Authorization"))
	if err != nil {
		if errors.Is(err, ErrInvalidToken) {
			return "", a.Reject(r)
		}
		return "", err
	}
	a.touch(ctx, bot)
	return bot, nil
}

// Reject counts r as a failed attempt of its address and returns the error to
// answer it with (WriteError): ErrInvalidToken, or errTooManyFailures for an
// address with too many of them. Endpoints with tokens of their own use it, so
// that all of them count together.
func (a *Authenticator) Reject(r *http.Request) error {
	ip := a.ClientIP(r)
	addr := ThrottleKey(ip)
	// While blocked nothing is counted or logged, so that the block ends on
	// time and cannot flood the log.
	if a.blocked(addr) {
		return errTooManyFailures
	}
	a.fail(addr, ip)
	return ErrInvalidToken
}

var errTooManyFailures = errors.New("too many failed attempts")

func (a *Authenticator) check(ctx context.Context, header string) (string, error) {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", ErrInvalidToken
	}
	token = strings.TrimSpace(token)
	if len(token) != tokenLen || !strings.HasPrefix(token, tokenPrefix) {
		return "", ErrInvalidToken
	}
	candidates, err := a.opts.Clients.ClientsByPrefix(ctx, token[:lookupLen])
	if err != nil {
		return "", err
	}
	hash := []byte(HashToken(token))
	for _, c := range candidates {
		if subtle.ConstantTimeCompare(hash, []byte(c.TokenHash)) == 1 && !c.Disabled {
			return c.Name, nil
		}
	}
	return "", ErrInvalidToken
}

// touchInterval limits the last-used writes to one per bot and minute.
const touchInterval = time.Minute

func (a *Authenticator) touch(ctx context.Context, bot string) {
	now := a.opts.Clock.Now()
	a.mu.Lock()
	last, ok := a.touched[bot]
	if ok && now.Sub(last) < touchInterval {
		a.mu.Unlock()
		return
	}
	a.touched[bot] = now
	a.mu.Unlock()
	if err := a.opts.Clients.TouchClient(ctx, bot); err != nil {
		a.log.Debug("recording token use failed", "bot", bot, "error", err.Error())
	}
}

// acquire applies the per-bot rate and concurrency limits. release must be
// called if it returns true.
func (a *Authenticator) acquire(bot string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.opts.Rate > 0 {
		l, ok := a.limiters[bot]
		if !ok {
			l = rate.NewLimiter(rate.Limit(a.opts.Rate), max(a.opts.Burst, 1))
			a.limiters[bot] = l
		}
		if !l.AllowN(a.opts.Clock.Now(), 1) {
			return false
		}
	}
	if a.opts.MaxConcurrent > 0 && a.inflight[bot] >= a.opts.MaxConcurrent {
		return false
	}
	a.inflight[bot]++
	return true
}

func (a *Authenticator) release(bot string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.inflight[bot]--; a.inflight[bot] <= 0 {
		delete(a.inflight, bot)
	}
}

// Acquire applies the limits of bot to a request outside of Middleware. If ok,
// release must be called when the request ends.
func (a *Authenticator) Acquire(bot string) (release func(), ok bool) {
	if !a.acquire(bot) {
		a.log.Info("bot over its request limits", "bot", bot)
		return nil, false
	}
	return sync.OnceFunc(func() { a.release(bot) }), true
}

// Middleware authenticates every request (stateless: no sessions) and puts
// the bot name into the request context. Answers: 401 for a missing or
// invalid token, 429 after too many failures from the address or when the
// bot exceeds its limits, 503 if the token store fails.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bot, err := a.Authenticate(r.Context(), r)
		if err != nil {
			a.WriteError(w, err)
			return
		}
		release, ok := a.Acquire(bot)
		if !ok {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		defer release()
		next.ServeHTTP(w, r.WithContext(WithBot(r.Context(), bot)))
	})
}

// WriteError answers a failed Authenticate: 429 after too many failures
// from the address, 401 for a missing or invalid token, 503 if the token
// store fails.
func (a *Authenticator) WriteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errTooManyFailures):
		w.Header().Set("Retry-After", "900")
		http.Error(w, "too many failed attempts", http.StatusTooManyRequests)
	case errors.Is(err, ErrInvalidToken):
		w.Header().Set("WWW-Authenticate", `Bearer realm="mcportal"`)
		http.Error(w, "missing or invalid bot token", http.StatusUnauthorized)
	default:
		a.log.Error("checking a bot token failed", "error", err.Error())
		http.Error(w, "authentication unavailable", http.StatusServiceUnavailable)
	}
}

// ParsePrefixes parses a comma-separated list of CIDRs or addresses.
func ParsePrefixes(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !strings.Contains(part, "/") {
			addr, err := netip.ParseAddr(part)
			if err != nil {
				return nil, err
			}
			out = append(out, netip.PrefixFrom(addr.Unmap(), addr.Unmap().BitLen()))
			continue
		}
		p, err := netip.ParsePrefix(part)
		if err != nil {
			return nil, err
		}
		out = append(out, p.Masked())
	}
	return out, nil
}
