package metrics

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func render(t *testing.T, r *Registry) string {
	t.Helper()
	var b strings.Builder
	if _, err := r.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

const droppedZero = "# HELP metrics_series_dropped_total Label combinations dropped because a metric reached its series limit.\n" +
	"# TYPE metrics_series_dropped_total counter\nmetrics_series_dropped_total 0\n"

func TestCounterOutput(t *testing.T) {
	r := New()
	c := r.NewCounter("app_calls_total", "Calls.\nSecond line \\ here.", "server", "outcome")
	c.Inc("b", "ok")
	c.Inc("a", "ok")
	c.Inc("a", "ok")
	c.Inc("a", "error")
	r.NewCounter("app_empty_total", "No samples yet.")
	plain := r.NewCounter("app_plain_total", "No labels.")
	plain.Inc()

	want := "# HELP app_calls_total Calls.\\nSecond line \\\\ here.\n# TYPE app_calls_total counter\n" +
		`app_calls_total{server="a",outcome="error"} 1` + "\n" +
		`app_calls_total{server="a",outcome="ok"} 2` + "\n" +
		`app_calls_total{server="b",outcome="ok"} 1` + "\n" +
		"# HELP app_empty_total No samples yet.\n# TYPE app_empty_total counter\n" +
		"# HELP app_plain_total No labels.\n# TYPE app_plain_total counter\napp_plain_total 1\n" +
		droppedZero
	if diff := cmp.Diff(want, render(t, r)); diff != "" {
		t.Errorf("output (-want +got):\n%s", diff)
	}
}

func TestLabelValuesAreEscaped(t *testing.T) {
	r := New()
	c := r.NewCounter("app_x_total", "x", "v")
	c.Inc("quote\" back\\slash\nnewline")
	c.Inc("bad\xffutf8")
	got := render(t, r)
	for _, want := range []string{
		`app_x_total{v="quote\" back\\slash\nnewline"} 1`,
		"app_x_total{v=\"bad\uFFFDutf8\"} 1",
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
	// One line per sample: no raw newline inside a label.
	for line := range strings.SplitSeq(strings.TrimSpace(got), "\n") {
		if !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "app_x_total") && !strings.HasPrefix(line, "metrics_series") {
			t.Errorf("stray line %q", line)
		}
	}
}

func TestHistogramOutput(t *testing.T) {
	r := New()
	h := r.NewHistogram("app_seconds", "Duration.", []float64{0.1, 1}, "server")
	for _, v := range []float64{0.05, 0.1, 0.5, 2, 30} {
		h.Observe(v, "a")
	}
	h.Observe(0.2, "b")
	want := "# HELP app_seconds Duration.\n# TYPE app_seconds histogram\n" +
		`app_seconds_bucket{server="a",le="0.1"} 2` + "\n" + // the bound is inclusive
		`app_seconds_bucket{server="a",le="1"} 3` + "\n" +
		`app_seconds_bucket{server="a",le="+Inf"} 5` + "\n" +
		`app_seconds_sum{server="a"} 32.65` + "\n" +
		`app_seconds_count{server="a"} 5` + "\n" +
		`app_seconds_bucket{server="b",le="0.1"} 0` + "\n" +
		`app_seconds_bucket{server="b",le="1"} 1` + "\n" +
		`app_seconds_bucket{server="b",le="+Inf"} 1` + "\n" +
		`app_seconds_sum{server="b"} 0.2` + "\n" +
		`app_seconds_count{server="b"} 1` + "\n" + droppedZero
	if diff := cmp.Diff(want, render(t, r)); diff != "" {
		t.Errorf("output (-want +got):\n%s", diff)
	}
}

func TestGaugeFunc(t *testing.T) {
	r := New()
	r.NewGaugeFunc("app_up", "Up.", []string{"server"}, func() []Sample {
		return []Sample{{[]string{"b"}, 0}, {[]string{"a"}, 1}, {[]string{"too", "many"}, 1}}
	})
	r.NewGaugeFunc("app_info", "Info.", []string{"version"}, func() []Sample { return []Sample{{[]string{"1.0"}, 1}} })
	want := "# HELP app_info Info.\n# TYPE app_info gauge\napp_info{version=\"1.0\"} 1\n" +
		"# HELP app_up Up.\n# TYPE app_up gauge\napp_up{server=\"a\"} 1\napp_up{server=\"b\"} 0\n" + droppedZero
	if diff := cmp.Diff(want, render(t, r)); diff != "" {
		t.Errorf("output (-want +got):\n%s", diff)
	}
}

// A metric never keeps more than MaxSeries label combinations, whatever the
// caller passes; the rest is counted.
func TestSeriesLimit(t *testing.T) {
	r := New()
	c := r.NewCounter("app_x_total", "x", "v")
	h := r.NewHistogram("app_h", "h", []float64{1}, "v")
	for i := range MaxSeries + 50 {
		c.Inc(strconv.Itoa(i))
		h.Observe(1, strconv.Itoa(i))
	}
	c.Inc("0") // existing series still count
	got := render(t, r)
	if n := strings.Count(got, "\napp_x_total{"); n != MaxSeries {
		t.Errorf("counter series = %d, want %d", n, MaxSeries)
	}
	if !strings.Contains(got, `app_x_total{v="0"} 2`) {
		t.Error("an existing series stopped counting at the limit")
	}
	if !strings.Contains(got, "metrics_series_dropped_total 100\n") {
		t.Errorf("dropped counter wrong:\n%s", got[strings.LastIndex(got, "metrics_series_dropped_total"):])
	}
}

func TestRegistrationErrors(t *testing.T) {
	r := New()
	r.NewCounter("app_x_total", "x")
	tests := map[string]func(){
		"duplicate":         func() { r.NewCounter("app_x_total", "x") },
		"bad metric name":   func() { r.NewCounter("1bad", "x") },
		"bad label name":    func() { r.NewCounter("app_y_total", "x", "bad-label") },
		"reserved label":    func() { r.NewCounter("app_z_total", "x", "__name") },
		"unsorted bounds":   func() { r.NewHistogram("app_h1", "x", []float64{2, 1}) },
		"repeated bounds":   func() { r.NewHistogram("app_h2", "x", []float64{1, 1}) },
		"wrong value count": func() { r.NewCounter("app_w_total", "x", "a").Inc("1", "2") },
	}
	for name, f := range tests {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("no panic")
				}
			}()
			f()
		})
	}
}

func TestConcurrentUse(t *testing.T) {
	r := New()
	c := r.NewCounter("app_x_total", "x", "v")
	h := r.NewHistogram("app_h", "h", []float64{1}, "v")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 200 {
				c.Inc(strconv.Itoa(i % 3))
				h.Observe(0.5, strconv.Itoa(i%3))
				_ = render(t, r)
			}
		})
	}
	wg.Wait()
	total := 0
	for _, v := range []string{"0", "1", "2"} {
		var n int
		line := ""
		for l := range strings.SplitSeq(render(t, r), "\n") {
			if strings.HasPrefix(l, `app_x_total{v="`+v+`"}`) {
				line = l
			}
		}
		if _, err := fmt.Sscanf(line[strings.LastIndex(line, " ")+1:], "%d", &n); err != nil {
			t.Fatal(err)
		}
		total += n
	}
	if total != 1600 {
		t.Errorf("counted %d, want 1600", total)
	}
}

func TestHandler(t *testing.T) {
	r := New()
	r.NewCounter("app_x_total", "x").Inc()
	do := func(h http.Handler, method, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/metrics", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	t.Run("without token", func(t *testing.T) {
		rec := do(r.Handler(""), http.MethodGet, "")
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "app_x_total 1") {
			t.Errorf("GET = %d %q", rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); ct != "text/plain; version=0.0.4; charset=utf-8" {
			t.Errorf("Content-Type = %q", ct)
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Error("missing Cache-Control: no-store")
		}
	})
	t.Run("with token", func(t *testing.T) {
		h := r.Handler("s3cret-token")
		for name, auth := range map[string]string{
			"none": "", "wrong": "Bearer nope", "prefix": "Bearer s3cret-toke", "longer": "Bearer s3cret-token2",
			"basic": "Basic s3cret-token", "no scheme": "s3cret-token", "lowercase scheme": "bearer s3cret-token",
		} {
			rec := do(h, http.MethodGet, auth)
			if rec.Code != 401 || rec.Header().Get("WWW-Authenticate") == "" || strings.Contains(rec.Body.String(), "app_x") {
				t.Errorf("%s: GET = %d %q, want 401 without metrics", name, rec.Code, rec.Body.String())
			}
		}
		if rec := do(h, http.MethodGet, "Bearer s3cret-token"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "app_x_total 1") {
			t.Errorf("GET with token = %d %q", rec.Code, rec.Body.String())
		}
	})
	t.Run("methods", func(t *testing.T) {
		h := r.Handler("")
		if rec := do(h, http.MethodHead, ""); rec.Code != 200 || rec.Body.Len() != 0 {
			t.Errorf("HEAD = %d with %d bytes", rec.Code, rec.Body.Len())
		}
		for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			if rec := do(h, m, ""); rec.Code != 405 {
				t.Errorf("%s = %d, want 405", m, rec.Code)
			}
		}
		// The method check also protects the token path.
		if rec := do(r.Handler("t"), http.MethodPost, "Bearer t"); rec.Code != 405 {
			t.Errorf("POST with token = %d, want 405", rec.Code)
		}
	})
}

// A gauge function that returns more than MaxSeries samples writes only
// MaxSeries of them, and the samples it leaves out are counted in
// metrics_series_dropped_total, once per dropped sample and scrape, like a
// dropped counter update.
func TestGaugeFuncSeriesLimitIsCounted(t *testing.T) {
	r := New()
	r.NewGaugeFunc("app_g", "g", []string{"v"}, func() []Sample {
		out := make([]Sample, MaxSeries+7)
		for i := range out {
			out[i] = Sample{Values: []string{strconv.Itoa(i)}, Value: 1}
		}
		return out
	})
	for scrape := 1; scrape <= 2; scrape++ {
		got := render(t, r)
		if n := strings.Count(got, "\napp_g{"); n != MaxSeries {
			t.Errorf("scrape %d: gauge samples = %d, want %d", scrape, n, MaxSeries)
		}
		want := fmt.Sprintf("metrics_series_dropped_total %d\n", 7*scrape)
		if !strings.Contains(got, want) {
			t.Errorf("scrape %d: want %q, got:\n%s", scrape, want, got[strings.LastIndex(got, "metrics_series_dropped_total"):])
		}
	}
}
