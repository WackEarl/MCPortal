package main

import (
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
			for _, info := range sv.List() {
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
			for _, info := range sv.List() {
				if info.MemoryBytes != nil {
					out = append(out, metrics.Sample{Values: []string{info.Name}, Value: float64(*info.MemoryBytes)})
				}
			}
			return out
		})
	reg.NewGaugeFunc("mcportal_server_cpu_percent", "CPU use of the process tree of each running stdio server since the previous status request or scrape, in percent of one core; absent until there is a previous one, and as for mcportal_server_memory_bytes.",
		[]string{"server"}, func() []metrics.Sample {
			var out []metrics.Sample
			for _, info := range sv.List() {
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
