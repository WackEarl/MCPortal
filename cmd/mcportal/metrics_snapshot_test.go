package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/supervisor"
)

// fakeLister counts its calls; the first call returns cpu, later calls none
// (as the CPU meter does for a sample taken less than 0.5 s after the last).
type fakeLister struct {
	calls     int
	mem       int64
	cpuOnce   bool
	cpu       float64
	byCallMem bool
}

func (f *fakeLister) List() []supervisor.Info {
	f.calls++
	mem := f.mem
	if f.byCallMem {
		mem = f.mem * int64(f.calls)
	}
	up := supervisor.Info{Name: "a", Status: supervisor.StatusUp, MemoryBytes: &mem}
	if !f.cpuOnce || f.calls == 1 {
		cpu := f.cpu
		up.CPUPercent = &cpu
	}
	return []supervisor.Info{up, {Name: "b", Status: supervisor.StatusSleeping}}
}

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func scrape(t *testing.T, m *portalMetrics) string {
	t.Helper()
	var buf bytes.Buffer
	if _, err := m.reg.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestPortalMetricsSnapshotListsOncePerScrape(t *testing.T) {
	f := &fakeLister{mem: 1000, cpu: 12.5}
	clk := &fakeClock{t: time.Unix(1000, 0)}
	out := scrape(t, newPortalMetricsFrom("test", f, clk.now))
	if f.calls != 1 {
		t.Errorf("List was called %d times in one scrape, want 1", f.calls)
	}
	for _, want := range []string{
		`mcportal_server_status{server="a",status="up"} 1`,
		`mcportal_server_status{server="b",status="sleeping"} 1`,
		`mcportal_server_memory_bytes{server="a"} 1000`,
		`mcportal_server_cpu_percent{server="a"} 12.5`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("scrape lacks %q:\n%s", want, out)
		}
	}
	for _, bad := range []string{`memory_bytes{server="b"}`, `cpu_percent{server="b"}`} {
		if strings.Contains(out, bad) {
			t.Errorf("scrape has %q for the sleeping server:\n%s", bad, out)
		}
	}
}

func TestPortalMetricsSnapshotRefreshesAfterTTL(t *testing.T) {
	f := &fakeLister{mem: 1000, cpu: 1, byCallMem: true}
	clk := &fakeClock{t: time.Unix(1000, 0)}
	m := newPortalMetricsFrom("test", f, clk.now)
	scrape(t, m)
	clk.t = clk.t.Add(3 * time.Second)
	out := scrape(t, m)
	if f.calls != 2 {
		t.Errorf("List was called %d times in two scrapes 3 s apart, want 2", f.calls)
	}
	if want := `mcportal_server_memory_bytes{server="a"} 2000`; !strings.Contains(out, want) {
		t.Errorf("second scrape lacks the new value %q:\n%s", want, out)
	}
}

// The CPU value must not depend on which gauge asks first: the fake gives it
// only to the first List call of the scrape.
func TestPortalMetricsCPUDoesNotDependOnGaugeOrder(t *testing.T) {
	f := &fakeLister{mem: 1, cpu: 7, cpuOnce: true}
	clk := &fakeClock{t: time.Unix(1000, 0)}
	out := scrape(t, newPortalMetricsFrom("test", f, clk.now))
	if want := `mcportal_server_cpu_percent{server="a"} 7`; !strings.Contains(out, want) {
		t.Errorf("scrape lacks the CPU series %q:\n%s", want, out)
	}
}
