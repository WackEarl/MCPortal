package unlock

import (
	"sync"
	"time"

	"github.com/WackEarl/mcportal/internal/store"
)

// refusedForGood is the problem of a request that the approval service will
// never accept.
const refusedForGood = "the approval service refused this request, so nobody is asked there; the operator can decide on the password page or with the mcportal command"

// toolsNotShown is the problem of a request for several tools at an approval
// service that cannot show the list.
const toolsNotShown = "the approval service cannot show a list of tools (its unlock action has no parameter \"tools\"), so nobody is asked there; the operator can decide on the password page or with the mcportal command, or ask for one tool at a time"

// refusedPause is how long a request waits after a failure that a new attempt
// at the next sweep is unlikely to mend, or that is costly to repeat.
const refusedPause = time.Minute

// hold keeps a request from being submitted: until until, or for as long as it
// is open if until is zero.
type hold struct {
	until   time.Time
	problem string
}

// holds is the memory of the requests that are not submitted for now, by
// request ID. It is lost with the process, which only means one more attempt.
// The zero value is ready to use.
type holds struct {
	mu sync.Mutex
	m  map[string]hold
}

func (h *holds) add(id string, until time.Time, problem string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.m == nil {
		h.m = map[string]hold{}
	}
	h.m[id] = hold{until, problem}
}

// problem returns the problem of a request that is held at now.
func (h *holds) problem(id string, now time.Time) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.m[id]
	if !ok || !e.until.IsZero() && !now.Before(e.until) {
		return "", false
	}
	return e.problem, true
}

func (h *holds) ids() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	ids := make([]string, 0, len(h.m))
	for id := range h.m {
		ids = append(ids, id)
	}
	return ids
}

// forget drops those of ids whose request is not among open. ids must have been
// taken before open was read: a request that was created and held in between is
// not in open and must stay.
func (h *holds) forget(ids []string, open []store.UnlockRequest) {
	pending := make(map[string]bool, len(open))
	for _, r := range open {
		pending[r.ID] = true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, id := range ids {
		if !pending[id] {
			delete(h.m, id)
		}
	}
}
