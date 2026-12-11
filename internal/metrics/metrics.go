// Package metrics is a small, dependency-free Prometheus exporter: counters,
// histograms and gauges with a few fixed labels, rendered in the text
// exposition format (version 0.0.4).
//
// It is built so that it can be copied unchanged into another service: it
// only depends on the standard library and knows nothing about its user. The rules it enforces:
//
//   - Label names and metric names are fixed at registration. Label values
//     come from the caller; callers must only pass values from small, known
//     sets (server names of the config, outcomes). To stay safe if one does
//     not, every metric holds at most [MaxSeries] series and counts the
//     rest in the registry's metrics_series_dropped_total.
//   - Nothing is ever recorded that the caller did not pass in explicitly:
//     no request data, no environment, no tokens.
//   - The handler is off unless the caller mounts it, and it can demand a
//     bearer token (see [Handler]).
package metrics

import (
	"bufio"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// MaxSeries is the largest number of label combinations one metric keeps.
// Further combinations are dropped and counted in the registry's overflow
// counter, so a bug or a hostile input cannot grow memory without limit.
const MaxSeries = 1000

var (
	metricName = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	labelName  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

// Registry holds the metrics and renders them. The zero value is not usable;
// use [New].
type Registry struct {
	overflow atomic.Uint64

	mu         sync.Mutex
	collectors []collector
	names      map[string]bool
}

// New returns an empty registry.
func New() *Registry {
	return &Registry{names: map[string]bool{}}
}

type collector interface {
	name() string
	write(w io.Writer)
}

func (r *Registry) register(c collector) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.names[c.name()] {
		panic("metrics: duplicate metric " + c.name())
	}
	r.names[c.name()] = true
	r.collectors = append(r.collectors, c)
}

func checkNames(name string, labels []string) {
	if !metricName.MatchString(name) {
		panic("metrics: invalid metric name " + strconv.Quote(name))
	}
	for _, l := range labels {
		if !labelName.MatchString(l) || strings.HasPrefix(l, "__") {
			panic("metrics: invalid label name " + strconv.Quote(l))
		}
	}
}

// WriteTo renders all metrics in the text exposition format, sorted by
// metric name and label values, so that the output is stable.
func (r *Registry) WriteTo(w io.Writer) (int64, error) {
	r.mu.Lock()
	cs := slices.Clone(r.collectors)
	r.mu.Unlock()
	slices.SortFunc(cs, func(a, b collector) int { return strings.Compare(a.name(), b.name()) })
	cw := &countWriter{w: bufio.NewWriter(w)}
	for _, c := range cs {
		c.write(cw)
	}
	fmt.Fprintf(cw, "# HELP metrics_series_dropped_total Label combinations dropped because a metric reached its series limit.\n"+
		"# TYPE metrics_series_dropped_total counter\nmetrics_series_dropped_total %d\n", r.overflow.Load())
	if err := cw.w.Flush(); err != nil && cw.err == nil {
		cw.err = err
	}
	return cw.n, cw.err
}

type countWriter struct {
	w   *bufio.Writer
	n   int64
	err error
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	if err != nil && c.err == nil {
		c.err = err
	}
	return n, err
}

// Handler serves the registry. With a non-empty token a request needs
// "Authorization: Bearer <token>" (compared in constant time); the answer to
// a request without it is 401 and says nothing about the metrics. Only GET
// and HEAD are served.
func (r *Registry) Handler(token string) http.Handler {
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if token != "" {
			got, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
			have := sha256.Sum256([]byte(got))
			if !ok || subtle.ConstantTimeCompare(have[:], want[:]) != 1 {
				w.Header().Set("WWW-Authenticate", `Bearer realm="metrics"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if req.Method == http.MethodHead {
			return
		}
		_, _ = r.WriteTo(w) // the client may have gone away
	})
}

// series is the shared storage of the labelled metrics.
type series[T any] struct {
	reg    *Registry
	labels []string

	mu sync.Mutex
	m  map[string]*entry[T]
}

type entry[T any] struct {
	values []string
	v      T
}

// get returns the entry for the label values, creating it with mk. It
// returns nil when the series limit is reached.
func (s *series[T]) get(values []string, mk func() T) *entry[T] {
	if len(values) != len(s.labels) {
		panic(fmt.Sprintf("metrics: %d label values for %d labels", len(values), len(s.labels)))
	}
	key := strings.Join(values, "\xff")
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.m[key]; ok {
		return e
	}
	if len(s.m) >= MaxSeries {
		s.reg.overflow.Add(1)
		return nil
	}
	e := &entry[T]{values: slices.Clone(values), v: mk()}
	s.m[key] = e
	return e
}

// sorted returns the entries ordered by label values.
func (s *series[T]) sorted() []*entry[T] {
	s.mu.Lock()
	out := make([]*entry[T], 0, len(s.m))
	for _, e := range s.m {
		out = append(out, e)
	}
	s.mu.Unlock()
	slices.SortFunc(out, func(a, b *entry[T]) int { return slices.Compare(a.values, b.values) })
	return out
}

func escapeLabel(v string) string {
	return strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`).Replace(strings.ToValidUTF8(v, "\uFFFD"))
}

func escapeHelp(v string) string {
	return strings.NewReplacer(`\`, `\\`, "\n", `\n`).Replace(v)
}

// labelString renders {a="x",b="y"} with optional extra pairs (for le).
func labelString(names, values []string, extra ...string) string {
	if len(names) == 0 && len(extra) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, n := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `%s="%s"`, n, escapeLabel(values[i]))
	}
	for i := 0; i+1 < len(extra); i += 2 {
		if len(names) > 0 || i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `%s="%s"`, extra[i], escapeLabel(extra[i+1]))
	}
	b.WriteByte('}')
	return b.String()
}

func formatFloat(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "+Inf"
	case math.IsInf(f, -1):
		return "-Inf"
	case math.IsNaN(f):
		return "NaN"
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

func header(w io.Writer, name, help, typ string) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, escapeHelp(help), name, typ)
}

// Counter is a monotonically increasing value per label combination.
type Counter struct {
	n, help string
	s       series[*atomic.Uint64]
}

// NewCounter registers a counter with the given label names.
func (r *Registry) NewCounter(name, help string, labels ...string) *Counter {
	checkNames(name, labels)
	c := &Counter{n: name, help: help, s: series[*atomic.Uint64]{reg: r, labels: labels, m: map[string]*entry[*atomic.Uint64]{}}}
	r.register(c)
	return c
}

// Inc adds one for the label values.
func (c *Counter) Inc(values ...string) {
	if e := c.s.get(values, func() *atomic.Uint64 { return new(atomic.Uint64) }); e != nil {
		e.v.Add(1)
	}
}

func (c *Counter) name() string { return c.n }

func (c *Counter) write(w io.Writer) {
	header(w, c.n, c.help, "counter")
	for _, e := range c.s.sorted() {
		fmt.Fprintf(w, "%s%s %d\n", c.n, labelString(c.s.labels, e.values), e.v.Load())
	}
}

// Histogram counts observations into fixed buckets per label combination.
type Histogram struct {
	n, help string
	bounds  []float64
	s       series[*histogramData]
}

type histogramData struct {
	mu      sync.Mutex
	buckets []uint64 // not cumulative; the last one is +Inf
	sum     float64
	count   uint64
}

// NewHistogram registers a histogram. bounds are the upper bounds of the
// buckets, strictly increasing; +Inf is added.
func (r *Registry) NewHistogram(name, help string, bounds []float64, labels ...string) *Histogram {
	checkNames(name, labels)
	if !slices.IsSorted(bounds) || len(slices.Compact(slices.Clone(bounds))) != len(bounds) {
		panic("metrics: histogram bounds must be strictly increasing")
	}
	h := &Histogram{n: name, help: help, bounds: slices.Clone(bounds),
		s: series[*histogramData]{reg: r, labels: labels, m: map[string]*entry[*histogramData]{}}}
	r.register(h)
	return h
}

// Observe records one value for the label values.
func (h *Histogram) Observe(v float64, values ...string) {
	e := h.s.get(values, func() *histogramData { return &histogramData{buckets: make([]uint64, len(h.bounds)+1)} })
	if e == nil {
		return
	}
	i, _ := slices.BinarySearch(h.bounds, v) // first bound >= v
	e.v.mu.Lock()
	e.v.buckets[i]++
	e.v.sum += v
	e.v.count++
	e.v.mu.Unlock()
}

func (h *Histogram) name() string { return h.n }

func (h *Histogram) write(w io.Writer) {
	header(w, h.n, h.help, "histogram")
	for _, e := range h.s.sorted() {
		e.v.mu.Lock()
		buckets, sum, count := slices.Clone(e.v.buckets), e.v.sum, e.v.count
		e.v.mu.Unlock()
		var cum uint64
		for i, b := range h.bounds {
			cum += buckets[i]
			fmt.Fprintf(w, "%s_bucket%s %d\n", h.n, labelString(h.s.labels, e.values, "le", formatFloat(b)), cum)
		}
		cum += buckets[len(h.bounds)]
		fmt.Fprintf(w, "%s_bucket%s %d\n", h.n, labelString(h.s.labels, e.values, "le", "+Inf"), cum)
		fmt.Fprintf(w, "%s_sum%s %s\n%s_count%s %d\n", h.n, labelString(h.s.labels, e.values), formatFloat(sum),
			h.n, labelString(h.s.labels, e.values), count)
	}
}

// Sample is one value of a gauge, with its label values.
type Sample struct {
	Values []string
	Value  float64
}

// GaugeFunc is a gauge whose samples are produced at scrape time.
type GaugeFunc struct {
	reg     *Registry
	n, help string
	labels  []string
	fn      func() []Sample
}

// NewGaugeFunc registers a gauge that calls fn on every scrape. fn must be
// fast and safe for concurrent use. At most [MaxSeries] samples are written;
// the samples beyond that are left out and counted in the registry's
// metrics_series_dropped_total, once per dropped sample and scrape.
func (r *Registry) NewGaugeFunc(name, help string, labels []string, fn func() []Sample) *GaugeFunc {
	checkNames(name, labels)
	g := &GaugeFunc{reg: r, n: name, help: help, labels: labels, fn: fn}
	r.register(g)
	return g
}

func (g *GaugeFunc) name() string { return g.n }

func (g *GaugeFunc) write(w io.Writer) {
	header(w, g.n, g.help, "gauge")
	samples := slices.Clone(g.fn()) // fn may return a slice it keeps
	// Samples whose labels do not fit the metric are a bug in fn; they are
	// left out without counting, because nothing was dropped for the limit.
	samples = slices.DeleteFunc(samples, func(s Sample) bool { return len(s.Values) != len(g.labels) })
	slices.SortFunc(samples, func(a, b Sample) int { return slices.Compare(a.Values, b.Values) })
	if len(samples) > MaxSeries {
		// Sorted first, so that the same samples are kept on every scrape.
		for range len(samples) - MaxSeries {
			g.reg.overflow.Add(1)
		}
		samples = samples[:MaxSeries]
	}
	for _, s := range samples {
		fmt.Fprintf(w, "%s%s %s\n", g.n, labelString(g.labels, s.Values), formatFloat(s.Value))
	}
}
