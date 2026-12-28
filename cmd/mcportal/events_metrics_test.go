package main

import (
	"bytes"
	"strings"
	"sync"
	"testing"

	"github.com/WackEarl/mcportal/internal/supervisor"
)

// Deliveries that finish before the metrics counter exists (the supervisor
// starts before the metrics are created) are counted once it is attached.
func TestEventDeliveriesBeforeAttachAreCounted(t *testing.T) {
	p := newPortalEvents(t.Context(), nil, "test")
	t.Cleanup(func() { p.close(t.Context(), eventsCloseTimeout) })
	p.onResult("ops", "delivered")
	p.onResult("ops", "delivered")
	p.onResult("ops", "failed")
	m := newPortalMetrics("test", supervisor.New(supervisor.Options{}))
	p.attach(m.reg)
	p.onResult("ops", "dropped")
	var buf bytes.Buffer
	if _, err := m.reg.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`mcportal_event_deliveries_total{receiver="ops",outcome="delivered"} 2`,
		`mcportal_event_deliveries_total{receiver="ops",outcome="failed"} 1`,
		`mcportal_event_deliveries_total{receiver="ops",outcome="dropped"} 1`,
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("metrics lack %q:\n%s", want, buf.String())
		}
	}
}

// Results reported while attach runs are counted exactly once.
func TestEventDeliveriesConcurrentWithAttachAreCounted(t *testing.T) {
	for range 50 {
		p := newPortalEvents(t.Context(), nil, "test")
		m := newPortalMetrics("test", supervisor.New(supervisor.Options{}))
		const n = 20
		var wg sync.WaitGroup
		for range n {
			wg.Go(func() { p.onResult("ops", "delivered") })
		}
		wg.Go(func() { p.attach(m.reg) })
		wg.Wait()
		p.close(t.Context(), eventsCloseTimeout)
		var buf bytes.Buffer
		if _, err := m.reg.WriteTo(&buf); err != nil {
			t.Fatal(err)
		}
		if want := `mcportal_event_deliveries_total{receiver="ops",outcome="delivered"} 20`; !strings.Contains(buf.String(), want) {
			t.Fatalf("metrics lack %q:\n%s", want, buf.String())
		}
	}
}
