package web

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/unlock"
)

// ServerStatus is one server as the status page shows it.
type ServerStatus struct {
	Name   string
	Kind   string // stdio, http, docker or download
	Status string // starting, up, down, sleeping, stopped or config_error
	// Since is when the current session came up; zero if none is up.
	Since time.Time
	// MemoryBytes and CPUPercent are set for a running stdio server only.
	MemoryBytes *int64
	CPUPercent  *float64
	// Tools is the number of known tools; ToolsKnown is false if unknown.
	Tools      int
	ToolsKnown bool
	// Error is the config error, or why the last start failed or the
	// connection was lost.
	Error string
}

// StatusText is the status in words.
func (s ServerStatus) StatusText() string {
	switch s.Status {
	case "up":
		return "running"
	case "down":
		return "down"
	case "config_error":
		return "config error"
	}
	return s.Status
}

// Uptime is how long the current session has been up, "-" if none is.
func (s ServerStatus) Uptime(now time.Time) string {
	if s.Since.IsZero() || s.Status != "up" {
		return "-"
	}
	d := now.Sub(s.Since)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d s", max(int(d.Seconds()), 0))
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d h %d min", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%d d %d h", int(d.Hours())/24, int(d.Hours())%24)
}

// Memory is the resident memory, human readable, "-" if unknown.
func (s ServerStatus) Memory() string {
	if s.MemoryBytes == nil {
		return "-"
	}
	b := float64(*s.MemoryBytes)
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GiB", b/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MiB", b/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.0f KiB", b/(1<<10))
	}
	return fmt.Sprintf("%d B", *s.MemoryBytes)
}

// CPU is the CPU use in percent of one core, "-" if unknown.
func (s ServerStatus) CPU() string {
	if s.CPUPercent == nil {
		return "-"
	}
	return fmt.Sprintf("%.1f %%", *s.CPUPercent)
}

// ToolCount is the number of tools, "-" if unknown.
func (s ServerStatus) ToolCount() string {
	if !s.ToolsKnown {
		return "-"
	}
	return strconv.Itoa(s.Tools)
}

func (p *Pages) serversData(s store.Session) map[string]any {
	var servers []ServerStatus
	if p.opts.Servers != nil {
		servers = slices.Clone(p.opts.Servers())
	}
	// The last error can quote an upstream server.
	for i := range servers {
		servers[i].Error = unlock.EscapeInvisible(servers[i].Error)
	}
	return map[string]any{
		"Title": "Servers", "Nav": "servers", "CSRF": s.CSRF, "Now": p.opts.Clock.Now(), "Servers": servers,
		"LiveURL": "/servers/live", "LoginURL": "/login?next=/servers",
	}
}

func (p *Pages) servers(w http.ResponseWriter, _ *http.Request, _ store.Operator, s store.Session) {
	p.render(w, http.StatusOK, "servers.html", p.serversData(s))
}

// serversLive answers the status page's background refresh.
func (p *Pages) serversLive(w http.ResponseWriter, _ *http.Request, _ store.Operator, s store.Session) {
	p.render(w, http.StatusOK, "servers-live.html", p.serversData(s))
}
