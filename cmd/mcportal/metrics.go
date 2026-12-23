package main

import (
	"sync"
	"time"

	"github.com/WackEarl/mcportal/internal/hub"
	"github.com/WackEarl/mcportal/internal/metrics"
	"github.com/WackEarl/mcportal/internal/supervisor"
)

// callBuckets are the upper bounds (seconds) of the call duration histogram:
// from fast local tools to the longest calls MCPortal lets run.
var callBuckets = []float64{0.01, 0.05, 0.1, 0.5, 1, 5, 10, 30, 60, 120, 300}

// serverStatuses are all values of supervisor.Status, so that the status
// gauge is a fixed set per server.
var serverStatuses = []supervisor.Status{
	supervisor.StatusStarting, supervisor.StatusUp, supervisor.StatusDown,
	supervisor.StatusSleeping, supervisor.StatusStopped, supervisor.StatusConfigError,
}

// lister is what the server gauges read: supervisor.Supervisor.
type lister interface{ List() []supervisor.Info }

// snapshotTTL is how long one reading of the server list serves the gauges.
// It only has to span one scrape; the gauges are written one after the other
// within milliseconds.
const snapshotTTL = 2 * time.Second

// listSnapshot gives the three server gauges one reading of the server list
// per scrape. List scans /proc and takes a CPU sample, and the CPU meter
// returns no value for a sample taken shortly after the previous one, so
// asking once per gauge cost three scans and left the CPU value to whichever
// gauge the registry wrote first.
type listSnapshot struct {
	list func() []supervisor.Info
	now  func() time.Time

	mu    sync.Mutex
	at    time.Time
	infos []supervisor.Info
}

// get returns the current reading, or a new one if it is older than
// snapshotTTL. The caller must only read the result.
func (s *listSnapshot) get() []supervisor.Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.now(); s.infos == nil || t.Sub(s.at) >= snapshotTTL {
		s.infos = s.list()
		if s.infos == nil {
			s.infos = []supervisor.Info{}
		}
		s.at = t
	}
	return s.infos
}

// portalMetrics are MCPortal's metrics. Labels are limited to the server (a
// name from mcp.json or "unknown"), the tool (a tool of that server or
// "unknown") and the outcome (a fixed set); nothing a bot sends, no bot
// names, arguments, results or tokens ever becomes a label.
type portalMetrics struct {
	reg      *metrics.Registry
	calls    *metrics.Counter
	duration *metrics.Histogram
	secrets  *metrics.Counter
}

func newPortalMetrics(version string, sv *supervisor.Supervisor) *portalMetrics {
	return newPortalMetricsFrom(version, sv, time.Now)
}

// newPortalMetricsFrom is newPortalMetrics with the source of the server list
// and the clock given (for tests).
func newPortalMetricsFrom(version string, sv lister, now func() time.Time) *portalMetrics {
	snap := &listSnapshot{list: sv.List, now: now}
	reg := metrics.New()
	m := &portalMetrics{
		reg: reg,
		calls: reg.NewCounter("mcportal_tool_calls_total",
			"Finished call_tool requests by server, tool and outcome (ok, tool_error, denied or the error code).",
			"server", "tool", "outcome"),
		duration: reg.NewHistogram("mcportal_tool_call_duration_seconds",
			"Duration of call_tool requests, including waking the server and the unlock check.",
			callBuckets, "server"),
		secrets: reg.NewCounter("mcportal_secret_findings_total",
			"Calls in which a server with secretScan found a secret, by server, direction (arguments, result) and action (warn, block).",
			"server", "direction", "action"),
	}
	reg.NewGaugeFunc("mcportal_build_info", "Version of this MCPortal; the value is always 1.",
		[]string{"version"}, func() []metrics.Sample { return []metrics.Sample{{Values: []string{version}, Value: 1}} })
	reg.NewGaugeFunc("mcportal_server_status", "State of each configured server: 1 for its current status, 0 for the others.",
		[]string{"server", "status"}, func() []metrics.Sample {
			var out []metrics.Sample
			for _, info := range snap.get() {
				for _, st := range serverStatuses {
					v := 0.0
					if info.Status == st {
						v = 1
					}
					out = append(out, metrics.Sample{Values: []string{info.Name, string(st)}, Value: v})
				}
			}
			return out
		})
	reg.NewGaugeFunc("mcportal_server_memory_bytes", "Resident memory of the process tree of each running stdio server; absent for servers that are not running, for HTTP and docker servers and where it cannot be read.",
		[]string{"server"}, func() []metrics.Sample {
			var out []metrics.Sample
			for _, info := range snap.get() {
				if info.MemoryBytes != nil {
					out = append(out, metrics.Sample{Values: []string{info.Name}, Value: float64(*info.MemoryBytes)})
				}
			}
			return out
		})
	reg.NewGaugeFunc("mcportal_server_cpu_percent", "CPU use of the process tree of each running stdio server since the previous status request or scrape, in percent of one core; absent until there is a previous one, and as for mcportal_server_memory_bytes.",
		[]string{"server"}, func() []metrics.Sample {
			var out []metrics.Sample
			for _, info := range snap.get() {
				if info.CPUPercent != nil {
					out = append(out, metrics.Sample{Values: []string{info.Name}, Value: *info.CPUPercent})
				}
			}
			return out
		})
	return m
}

// onCall records one finished call_tool (hub.Options.OnCall).
func (m *portalMetrics) onCall(ev hub.CallEvent) {
	m.calls.Inc(ev.Server, ev.Tool, ev.Outcome)
	m.duration.Observe(ev.Duration.Seconds(), ev.Server)
}

// onSecret counts one call in which a secret was found (secretWatch.count).
func (m *portalMetrics) onSecret(server, direction, action string) {
	m.secrets.Inc(server, direction, action)
}
