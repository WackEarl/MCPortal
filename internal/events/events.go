// Package events delivers signed webhook notifications about what happens in
// MCPortal (servers going down and up, unlocks granted, expired and revoked)
// to receivers the operator configured.
//
// The rules:
//
//   - Emit never blocks. Every receiver has a small bounded queue; when it is
//     full the event is dropped for that receiver and counted. A slow or dead
//     receiver can therefore never slow down a request or a supervisor.
//   - Deliveries run on their own goroutines, with a timeout per attempt and a
//     bounded number of retries with growing waits.
//   - Every attempt is signed with HMAC-SHA256 over the timestamp and the
//     body: X-Mcportal-Signature: t=<unix>,v1=<hex HMAC-SHA256(secret, t + "." + body)>.
//   - A receiver can add fixed headers (for example "Authorization: Bearer
//     <key>") for endpoints that do not verify the signature; the signature
//     headers stay.
//   - Redirects are not followed, and receiver URLs, secrets and the values
//     of the fixed headers never reach a log line or an error.
//
// The package only depends on the standard library.
package events

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Event types.
const (
	ServerDown    = "server_down"
	ServerUp      = "server_up"
	UnlockGranted = "unlock_granted"
	UnlockExpired = "unlock_expired"
	UnlockRevoked = "unlock_revoked"
	ToolChanged   = "tool_changed"
	// SecretDetected is a secret found in the arguments of a call or in a
	// result (see the server field "secretScan").
	SecretDetected = "secret_detected"
)

// Types lists all event types.
var Types = []string{ServerDown, ServerUp, UnlockGranted, UnlockExpired, UnlockRevoked, ToolChanged, SecretDetected}

// ValidType reports whether s is an event type.
func ValidType(s string) bool { return slices.Contains(Types, s) }

// Request headers of a delivery.
const (
	HeaderSignature = "X-Mcportal-Signature"
	HeaderEvent     = "X-Mcportal-Event"
	HeaderDelivery  = "X-Mcportal-Delivery"
)

// Event is one notification. Data only holds the documented fields of the
// type, nothing else.
type Event struct {
	ID        string         `json:"id"`
	Type      string         `json:"type"`
	CreatedAt time.Time      `json:"created_at"`
	Data      map[string]any `json:"data"`
}

// Receiver is one configured webhook receiver.
type Receiver struct {
	Name   string
	URL    string
	Secret string
	// Headers are fixed extra request headers (canonical names, resolved
	// values), for endpoints that want for example "Authorization: Bearer
	// <key>". Their values are secrets: they are never logged or shown. The
	// configuration refuses the names MCPortal sets itself.
	Headers map[string]string
	// Types are the event types it wants, sorted; nil or empty means all.
	Types []string
	// Bots and Servers narrow the events down by the "bot" and "server" field
	// of their data (exact names, sorted); nil or empty means no restriction.
	// An event whose data lacks the field does not match a filter on it, so
	// Bots never matches server_down or server_up.
	Bots    []string
	Servers []string
	Timeout time.Duration
	// Retries is the number of repeats after a failed first attempt.
	Retries int
}

// wants reports whether the receiver takes an event of type typ with data.
func (r Receiver) wants(typ string, data map[string]any) bool {
	return (len(r.Types) == 0 || slices.Contains(r.Types, typ)) &&
		fieldMatches(r.Bots, data["bot"]) && fieldMatches(r.Servers, data["server"])
}

// fieldMatches reports whether v is one of allowed; an empty list allows
// everything, including events that do not have the field.
func fieldMatches(allowed []string, v any) bool {
	if len(allowed) == 0 {
		return true
	}
	s, ok := v.(string)
	return ok && slices.Contains(allowed, s)
}

// CarriesBot reports whether events of type typ name a bot in their data. The
// server events do not: they are about a server, not about who uses it.
func CarriesBot(typ string) bool {
	switch typ {
	case UnlockGranted, UnlockExpired, UnlockRevoked, SecretDetected:
		return true
	}
	return false
}

// equal reports whether two receivers deliver the same way.
func (r Receiver) equal(o Receiver) bool {
	return r.Name == o.Name && r.URL == o.URL && r.Secret == o.Secret && r.Timeout == o.Timeout &&
		r.Retries == o.Retries && maps.Equal(r.Headers, o.Headers) && slices.Equal(r.Types, o.Types) &&
		slices.Equal(r.Bots, o.Bots) && slices.Equal(r.Servers, o.Servers)
}

// Delivery outcomes reported to Options.OnResult.
const (
	OutcomeDelivered = "delivered"
	OutcomeFailed    = "failed"  // all attempts failed
	OutcomeDropped   = "dropped" // the queue was full, or the dispatcher stopped first
)

// Limits.
const (
	// QueueSize is the number of events a receiver can have waiting.
	QueueSize = 256
	// MaxBackoff caps the wait between two attempts.
	MaxBackoff = 30 * time.Second
	// maxResponseBytes is how much of a response is read (and thrown away).
	maxResponseBytes = 4 << 10
)

// Options configure a Dispatcher.
type Options struct {
	Logger  *slog.Logger
	Version string
	// Client is used for the deliveries. Redirects are never followed, whatever
	// the client says. Default: http.DefaultTransport settings without a
	// client timeout (the receiver's timeout is used per attempt).
	Client *http.Client
	// Now returns the current time (tests).
	Now func() time.Time
	// Backoff is the wait before retry n (1 is the first retry). Default:
	// 1 s, 2 s, 4 s … capped at MaxBackoff.
	Backoff func(n int) time.Duration
	// OnResult is told about the final outcome of every event for every
	// receiver (name and one of the Outcome constants). It must be fast.
	OnResult func(receiver, outcome string)
}

// Dispatcher sends events to the receivers. Create it with New, replace the
// receivers with SetReceivers and stop it with Close.
type Dispatcher struct {
	opts   Options
	log    *slog.Logger
	client *http.Client

	ctx    context.Context
	cancel context.CancelFunc

	closing chan struct{} // closed by Close; workers finish their queue and end

	mu      sync.Mutex
	workers map[string]*worker
	closed  bool
	wg      sync.WaitGroup
}

// New returns a dispatcher without receivers. ctx is the parent of every
// delivery; cancelling it cuts them like Close does after its budget.
func New(ctx context.Context, opts Options) *Dispatcher {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Backoff == nil {
		opts.Backoff = defaultBackoff
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{}
	} else {
		c := *client
		client = &c
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	ctx, cancel := context.WithCancel(ctx)
	return &Dispatcher{opts: opts, log: opts.Logger, client: client, ctx: ctx, cancel: cancel, closing: make(chan struct{}), workers: map[string]*worker{}}
}

func defaultBackoff(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	return min(time.Second<<min(n-1, 10), MaxBackoff)
}

type worker struct {
	r     Receiver
	queue chan Event    // never closed: Emit may still be sending
	stop  chan struct{} // closed to end the worker
	// dropWarned limits the log to one line per run of dropped events.
	dropWarned atomic.Bool
}

// SetReceivers makes rs the receivers. A receiver that is unchanged keeps its
// queue; a changed or removed one is stopped, and what is still waiting in its
// queue is dropped (and counted).
func (d *Dispatcher) SetReceivers(rs []Receiver) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	keep := map[string]bool{}
	for _, r := range rs {
		keep[r.Name] = true
		if w, ok := d.workers[r.Name]; ok {
			if w.r.equal(r) {
				continue
			}
			d.stopWorker(w)
		}
		// The worker owns its copy: the caller may reuse its map.
		r.Headers = maps.Clone(r.Headers)
		w := &worker{r: r, queue: make(chan Event, QueueSize), stop: make(chan struct{})}
		d.workers[r.Name] = w
		d.wg.Go(func() { d.run(w) })
	}
	for name, w := range d.workers {
		if !keep[name] {
			d.stopWorker(w)
			delete(d.workers, name)
		}
	}
}

func (d *Dispatcher) stopWorker(w *worker) { close(w.stop) }

// Emit queues an event of the given type for every receiver that wants it
// (by type, and by the bot and server in data). It never blocks and never
// fails; data must only hold the documented fields.
func (d *Dispatcher) Emit(typ string, data map[string]any) {
	d.mu.Lock()
	var targets []*worker
	for _, w := range d.workers {
		if w.r.wants(typ, data) {
			targets = append(targets, w)
		}
	}
	closed := d.closed
	d.mu.Unlock()
	if closed || len(targets) == 0 {
		return
	}
	ev := Event{ID: newID(), Type: typ, CreatedAt: d.opts.Now().UTC().Truncate(time.Second), Data: data}
	for _, w := range targets {
		select {
		case w.queue <- ev:
		default:
			if w.dropWarned.CompareAndSwap(false, true) {
				d.log.Warn("events are dropped: the receiver's queue is full", "receiver", w.r.Name, "type", typ)
			}
			d.result(w.r.Name, OutcomeDropped)
		}
	}
}

// Close stops the dispatcher. Events that are queued or being retried get
// until ctx is done; afterwards they are dropped.
func (d *Dispatcher) Close(ctx context.Context) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	close(d.closing) // the workers finish what is queued, then end
	d.mu.Unlock()
	done := make(chan struct{})
	go func() { d.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	d.cancel() // cuts attempts and waits that are still running
	<-done
}

func (d *Dispatcher) result(receiver, outcome string) {
	if d.opts.OnResult != nil {
		d.opts.OnResult(receiver, outcome)
	}
}

func (d *Dispatcher) run(w *worker) {
	for {
		select {
		case <-w.stop:
			d.drop(w)
			return
		case <-d.closing:
			for { // what is queued still gets its attempts, until Close gives up
				select {
				case ev := <-w.queue:
					d.deliver(w, ev)
				default:
					return
				}
			}
		case ev := <-w.queue:
			d.deliver(w, ev)
		}
	}
}

// drop counts what is left in the queue of a stopped worker.
func (d *Dispatcher) drop(w *worker) {
	for {
		select {
		case <-w.queue:
			d.result(w.r.Name, OutcomeDropped)
		default:
			return
		}
	}
}

// errPermanent marks answers that are not worth repeating.
var errPermanent = errors.New("permanent")

// deliver sends ev, with the receiver's retries.
func (d *Dispatcher) deliver(w *worker, ev Event) {
	body, err := json.Marshal(ev)
	if err != nil {
		d.log.Error("event cannot be encoded", "type", ev.Type, "error", err.Error())
		d.result(w.r.Name, OutcomeFailed)
		return
	}
	var lastErr error
	for attempt := 0; attempt <= w.r.Retries; attempt++ {
		if attempt > 0 {
			t := time.NewTimer(d.opts.Backoff(attempt))
			select {
			case <-t.C:
			case <-w.stop:
				t.Stop()
				d.result(w.r.Name, OutcomeDropped)
				return
			case <-d.ctx.Done():
				t.Stop()
				d.result(w.r.Name, OutcomeDropped)
				return
			}
		}
		lastErr = d.attempt(w.r, ev, body)
		if lastErr == nil {
			w.dropWarned.Store(false)
			d.result(w.r.Name, OutcomeDelivered)
			return
		}
		if errors.Is(lastErr, errPermanent) || d.ctx.Err() != nil {
			break
		}
	}
	// Only the receiver's name and the kind of failure are logged: the URL
	// may carry a secret.
	d.log.Warn("event delivery failed", "receiver", w.r.Name, "type", ev.Type, "event", ev.ID, "error", lastErr.Error())
	d.result(w.r.Name, OutcomeFailed)
}

// attempt makes one signed POST.
func (d *Dispatcher) attempt(r Receiver, ev Event, body []byte) error {
	ctx, cancel := context.WithTimeout(d.ctx, r.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.URL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%w: bad request", errPermanent)
	}
	// The fixed headers first: whatever they hold, the ones below win.
	for k, v := range r.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "mcportal/"+d.opts.Version)
	req.Header.Set(HeaderEvent, ev.Type)
	req.Header.Set(HeaderDelivery, ev.ID)
	req.Header.Set(HeaderSignature, Sign(r.Secret, d.opts.Now(), body))
	resp, err := d.client.Do(req)
	if err != nil {
		// The error of net/http contains the URL; report only its kind.
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			return errors.New("timeout")
		case errors.Is(err, context.Canceled):
			return errors.New("canceled")
		}
		return errors.New("request failed")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusRequestTimeout, resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
		return fmt.Errorf("status %d", resp.StatusCode)
	default:
		// Includes redirects, which are never followed.
		return fmt.Errorf("%w: status %d", errPermanent, resp.StatusCode)
	}
}

// Sign returns the signature header value for body at t:
// "t=<unix>,v1=<hex HMAC-SHA256(secret, t + "." + body)>".
func Sign(secret string, t time.Time, body []byte) string {
	ts := strconv.FormatInt(t.Unix(), 10)
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + "."))
	m.Write(body)
	return "t=" + ts + ",v1=" + hex.EncodeToString(m.Sum(nil))
}

var idCounter atomic.Uint64

// newID returns a random identifier like "evt_9f86d081884c7d65".
func newID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on supported systems; keep IDs unique anyway.
		return "evt_" + strconv.FormatUint(idCounter.Add(1), 16)
	}
	return "evt_" + hex.EncodeToString(b[:])
}
