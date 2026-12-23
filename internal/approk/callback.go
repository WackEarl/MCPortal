package approk

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/unlock"
)

// Headers of approk callbacks.
const (
	HeaderSignature = "X-Approk-Signature"
	HeaderDelivery  = "X-Approk-Delivery"
	HeaderEvent     = "X-Approk-Event"
)

// Limits of the callback check.
const (
	maxCallbackBody = 64 << 10
	maxAge          = 5 * time.Minute
	maxFuture       = time.Minute

	defaultReadTimeout = 10 * time.Second

	// rejectLogWindow is the shortest time between two warnings about
	// rejected callbacks.
	rejectLogWindow = 10 * time.Second
)

// Sign returns the signature header value approk sends for body at t:
// "t=<unix>,v1=<hex HMAC-SHA256(secret, t + "." + body)>".
func Sign(secret string, t time.Time, body []byte) string {
	ts := strconv.FormatInt(t.Unix(), 10)
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + "."))
	m.Write(body)
	return "t=" + ts + ",v1=" + hex.EncodeToString(m.Sum(nil))
}

// Verify reports whether header is a valid signature of body for secret at
// now: the scheme of Sign, with the timestamp at most 5 minutes old and at
// most 1 minute in the future. Receivers of MCPortal's signed events use the
// same check.
func Verify(secret, header string, body []byte, now time.Time) bool {
	return verify(secret, header, body, now)
}

// verify checks a signature header: timestamp at most 5 min old and at
// most 1 min in the future, HMAC compared in constant time.
func verify(secret, header string, body []byte, now time.Time) bool {
	var ts, sig string
	for p := range strings.SplitSeq(header, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		switch k {
		case "t":
			ts = v
		case "v1":
			sig = v
		}
	}
	n, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || sig == "" {
		return false
	}
	t := time.Unix(n, 0)
	if d := now.Sub(t); d > maxAge || d < -maxFuture {
		return false
	}
	got, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + "."))
	m.Write(body)
	return hmac.Equal(m.Sum(nil), got)
}

// Deliveries remembers processed delivery IDs (replay protection).
type Deliveries interface {
	DeliveryKnown(ctx context.Context, id string) (bool, error)
	RecordDelivery(ctx context.Context, id string) error
}

// Reconciler checks a run back at approk and applies its outcome.
type Reconciler interface {
	ReconcileRun(ctx context.Context, runID string) error
}

// CallbackOptions configure the callback receiver.
type CallbackOptions struct {
	Secret     string
	Clock      clock.Clock
	Deliveries Deliveries
	Reconciler Reconciler
	Logger     *slog.Logger
	// ReadTimeout bounds reading the request body; default 10 s.
	ReadTimeout time.Duration
}

type callbackBody struct {
	DeliveryID string `json:"delivery_id"`
	Event      string `json:"event"`
	RunID      string `json:"run_id"`
}

// NewCallbackHandler returns the handler for POST /approk/callback. A
// callback grants nothing itself: it only triggers a read-back of the run
// (Reconciler), which decides with MCPortal's own record.
//
// Answers: 401 (no reason) for a wrong method, body, size or signature;
// 200 for known deliveries, unknown runs and processed callbacks; 503 if
// the read-back failed or the same delivery is being processed right now, so
// that approk retries.
func NewCallbackHandler(opts CallbackOptions) http.Handler {
	if opts.Clock == nil {
		opts.Clock = clock.Real()
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.ReadTimeout <= 0 {
		opts.ReadTimeout = defaultReadTimeout
	}
	log := opts.Logger
	// The same delivery that arrives again while it is still being
	// processed (a replay, or a proxy that retried early) must not start a
	// second read-back. It is answered 503, so that a sender retries and then
	// finds the delivery known.
	var inflight sync.Map
	// Rejected callbacks come from whoever can reach the path, so their
	// warnings are limited to one per window (both kinds together); the
	// line says how many were left out. The answers do not change.
	var (
		rejectMu         sync.Mutex
		rejectLast       time.Time
		rejectSuppressed int
	)
	warnRejected := func(msg, remote string) {
		rejectMu.Lock()
		defer rejectMu.Unlock()
		now := opts.Clock.Now()
		if !rejectLast.IsZero() && now.Sub(rejectLast) < rejectLogWindow {
			rejectSuppressed++
			return
		}
		if rejectSuppressed > 0 {
			log.Warn(msg, "remote", remote, "suppressed", rejectSuppressed)
		} else {
			log.Warn(msg, "remote", remote)
		}
		rejectSuppressed = 0
		rejectLast = now
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Fail closed: with an empty secret anybody could sign a callback.
		if r.Method != http.MethodPost || opts.Secret == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// A stalled body must not hold the connection; ignore servers that
		// cannot set a deadline (the server's own timeouts still apply).
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(opts.ReadTimeout))
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCallbackBody))
		if err != nil || !verify(opts.Secret, r.Header.Get(HeaderSignature), body, opts.Clock.Now()) {
			warnRejected("approk callback rejected", r.RemoteAddr)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var cb callbackBody
		if err := json.Unmarshal(body, &cb); err != nil || cb.DeliveryID == "" || len(cb.DeliveryID) > 128 {
			warnRejected("approk callback without a valid body", r.RemoteAddr)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// The delivery ID in the signed body counts; the header must agree.
		if h := r.Header.Get(HeaderDelivery); h != "" && h != cb.DeliveryID {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if _, busy := inflight.LoadOrStore(cb.DeliveryID, struct{}{}); busy {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		defer inflight.Delete(cb.DeliveryID)
		ctx := r.Context()
		known, err := opts.Deliveries.DeliveryKnown(ctx, cb.DeliveryID)
		if err != nil {
			log.Error("approk callback: reading deliveries failed", "error", err.Error())
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if known {
			w.WriteHeader(http.StatusOK)
			return
		}
		if cb.RunID != "" {
			if err := opts.Reconciler.ReconcileRun(unlock.WithTrigger(ctx, unlock.TriggerCallback), cb.RunID); err != nil {
				log.Warn("approk callback: reading the run back failed", "run", cb.RunID, "error", err.Error())
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		if err := opts.Deliveries.RecordDelivery(ctx, cb.DeliveryID); err != nil && !errors.Is(err, context.Canceled) {
			log.Error("approk callback: recording the delivery failed", "error", err.Error())
		}
		log.Debug("approk callback processed", "event", cb.Event, "run", cb.RunID)
		w.WriteHeader(http.StatusOK)
	})
}
