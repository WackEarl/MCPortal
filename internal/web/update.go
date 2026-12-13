package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The update hint tells the operator that a newer release exists. It is off
// unless MCPORTAL_UPDATE_CHECK is set to false. The latest release is read from
// GitHub in the background and cached; a page never waits for it and shows
// what is cached.
const (
	releasesURL    = "https://api.github.com/repos/WackEarl/MCPortal/releases/latest"
	releasePageURL = "https://github.com/WackEarl/MCPortal/releases/tag/"
	updateTTL      = 6 * time.Hour
	updateRetry    = 30 * time.Minute
	updateTimeout  = 5 * time.Second
	updateMaxBody  = 1 << 20
)

var releaseTagRE = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)$`)

// UpdateChecker caches the latest release tag.
type UpdateChecker struct {
	ctx    context.Context
	url    string
	client *http.Client
	now    func() time.Time

	mu      sync.Mutex
	latest  string // a stable tag such as v1.2.3, empty when unknown
	next    time.Time
	running bool
	// done, if set, is called after every refresh (tests wait on it).
	done func()
}

// NewUpdateChecker returns a checker that looks up the latest release of
// MCPortal on GitHub. The lookups end with ctx.
func NewUpdateChecker(ctx context.Context) *UpdateChecker {
	return &UpdateChecker{ctx: ctx, url: releasesURL, client: &http.Client{Timeout: updateTimeout}, now: time.Now}
}

// UpdateStatus is what the status page shows about updates.
type UpdateStatus struct {
	// State is "newer", "current" or "unknown".
	State  string
	Latest string
	URL    string
}

// Status returns the cached result for the running version and starts a
// refresh when the cache is stale. It does not wait for the network.
func (u *UpdateChecker) Status(running string) *UpdateStatus {
	u.mu.Lock()
	latest := u.latest
	if !u.running && !u.now().Before(u.next) && u.ctx.Err() == nil {
		u.running = true
		go u.refresh()
	}
	u.mu.Unlock()
	st := &UpdateStatus{State: "unknown"}
	if latest == "" {
		return st
	}
	st.Latest, st.URL = latest, releasePageURL+latest
	if newerThan(latest, running) {
		st.State = "newer"
	} else if _, ok := parseRelease(running); ok {
		st.State = "current"
	}
	return st
}

// refresh reads the latest release once. A failure keeps the old value and
// is tried again after updateRetry.
func (u *UpdateChecker) refresh() {
	tag, ok := u.fetch()
	u.mu.Lock()
	u.running = false
	if ok {
		u.latest, u.next = tag, u.now().Add(updateTTL)
	} else {
		u.next = u.now().Add(updateRetry)
	}
	done := u.done
	u.mu.Unlock()
	if done != nil {
		done()
	}
}

func (u *UpdateChecker) fetch() (string, bool) {
	ctx, cancel := context.WithTimeout(u.ctx, updateTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.url, nil)
	if err != nil {
		return "", false
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "mcportal-update-check")
	resp, err := u.client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	var rel struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, updateMaxBody)).Decode(&rel); err != nil {
		return "", false
	}
	if rel.Draft || rel.Prerelease {
		return "", false
	}
	if _, ok := parseRelease(rel.Tag); !ok {
		return "", false
	}
	return rel.Tag, true
}

// parseRelease reads a stable release tag such as v1.2.3.
func parseRelease(tag string) ([3]int, bool) {
	m := releaseTagRE.FindStringSubmatch(strings.TrimSpace(tag))
	if m == nil {
		return [3]int{}, false
	}
	var v [3]int
	for i := range v {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return [3]int{}, false
		}
		v[i] = n
	}
	return v, true
}

// newerThan reports whether the release tag latest is newer than the running
// version. A version that is not a stable release (a development build, a
// release candidate) is never told about an update: it cannot be compared.
func newerThan(latest, running string) bool {
	l, ok := parseRelease(latest)
	if !ok {
		return false
	}
	r, ok := parseRelease(running)
	if !ok {
		return false
	}
	for i := range l {
		if l[i] != r[i] {
			return l[i] > r[i]
		}
	}
	return false
}
