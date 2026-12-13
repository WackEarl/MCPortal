package web

import (
	"fmt"
	"net/http"
	"regexp"
	"runtime/debug"
	"strings"
	"time"

	"github.com/WackEarl/mcportal/internal/store"
)

// Build says which build of MCPortal is running. Version, Commit and Date
// come from the linker flags of a release build (see .goreleaser.yaml and
// the Dockerfile); what is missing is read from the build information that
// go build stores in the binary.
type Build struct {
	Version string
	Commit  string
	Date    string
}

// NewBuild completes the linker values with the build information of the
// binary: the revision and the commit time of the working tree it was built
// from. Values stay empty when the binary has no such information.
func NewBuild(version, commit, date string) Build {
	b := Build{Version: version, Commit: commit, Date: date}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			switch {
			case s.Key == "vcs.revision" && b.Commit == "":
				b.Commit = s.Value
			case s.Key == "vcs.time" && b.Date == "":
				b.Date = s.Value
			}
		}
	}
	return b
}

// Check is one light of the status page. State is "ok" (green), "warn"
// (amber), "failed" (red) or "off" (grey: the feature is not switched on,
// which is no fault). Text and Detail are fixed words: nothing from an error
// of a connection (address, token, path) is put into them.
type Check struct {
	Label  string
	State  string
	Text   string
	Detail string
}

var hexRE = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// shortCommit is the part of a commit hash that is shown; anything that is
// not a hash is shown as "unknown".
func shortCommit(c string) string {
	if !hexRE.MatchString(c) {
		return "unknown"
	}
	return c[:min(len(c), 12)]
}

// buildDate shows the build time in UTC, to the minute; an unreadable value
// is "unknown".
func buildDate(d string) string {
	t, err := time.Parse(time.RFC3339, d)
	if err != nil {
		return "unknown"
	}
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

// runningFor writes a duration for people: "5 min 3 s", "3 h 12 min", "2 d 4 h".
func runningFor(d time.Duration) string {
	d = max(d, 0).Truncate(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d s", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d min %d s", int(d.Minutes()), int(d.Seconds())%60)
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h %d min", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%d d %d h", int(d.Hours()/24), int(d.Hours())%24)
}

// serverOverview is the short summary of the configured servers: how many
// there are and how many are in each state. The names and states are the
// ones of the servers page and of GET /health; errors are not repeated here.
type serverOverview struct {
	Total   int
	Counts  []serverCount
	Servers []ServerStatus
	// Problems is the number of servers that are down or have a config error.
	Problems int
}

type serverCount struct {
	Status string
	Text   string
	N      int
}

// statusOrder is the order in which the states are listed.
var statusOrder = []string{"up", "starting", "sleeping", "stopped", "down", "config_error"}

func overviewOf(servers []ServerStatus) serverOverview {
	o := serverOverview{Total: len(servers), Servers: servers}
	n := map[string]int{}
	for _, s := range servers {
		n[s.Status]++
		if s.Status == "down" || s.Status == "config_error" {
			o.Problems++
		}
	}
	for _, st := range statusOrder {
		if n[st] > 0 {
			o.Counts = append(o.Counts, serverCount{Status: st, Text: ServerStatus{Status: st}.StatusText(), N: n[st]})
			delete(n, st)
		}
	}
	for st, c := range n { // a state this list does not know yet
		o.Counts = append(o.Counts, serverCount{Status: st, Text: ServerStatus{Status: st}.StatusText(), N: c})
	}
	return o
}

// statusPage is what the status page shows.
type statusPage struct {
	Version string
	Commit  string
	Built   string
	Started string
	Uptime  string
	Checks  []Check
	Servers serverOverview
	// Updates is nil when the update check is off.
	Updates *UpdateStatus
}

func (p *Pages) status(w http.ResponseWriter, r *http.Request, _ store.Operator, s store.Session) {
	now := p.opts.Clock.Now()
	page := statusPage{
		Version: strings.TrimSpace(p.opts.Build.Version),
		Commit:  shortCommit(p.opts.Build.Commit),
		Built:   buildDate(p.opts.Build.Date),
		Started: p.started.UTC().Format("2006-01-02 15:04:05 UTC"),
		Uptime:  runningFor(now.Sub(p.started)),
	}
	if p.opts.Checks != nil {
		page.Checks = p.opts.Checks(r.Context())
	}
	if p.opts.Servers != nil {
		page.Servers = overviewOf(p.opts.Servers())
	}
	if p.opts.Updates != nil {
		// The lookup runs in the background on the checker's own context, not the request's.
		page.Updates = p.opts.Updates.Status(page.Version) //nolint:contextcheck // see above
	}
	p.render(w, http.StatusOK, "status.html", map[string]any{"Title": "Status", "Nav": "status", "CSRF": s.CSRF, "Status": page})
}
