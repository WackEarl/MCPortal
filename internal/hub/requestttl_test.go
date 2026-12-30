package hub

import (
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/store"
)

// The bot is told an end that is 30 minutes away, for a time window and for a
// single call, and the request is open until then.
func TestRequestTTLAsTheBotSeesIt(t *testing.T) {
	for name, ask := range map[string]func(*env){
		"time window": func(e *env) {
			e.ok(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "send_mail", "minutes": 5}, &struct{}{})
		},
		"single call": func(e *env) { e.fails(ToolCallTool, mailCall, CodeLocked) },
	} {
		clk := clock.NewFake(time.Now())
		e := newEnvClock(t, nil, nil, clk)
		ask(e)
		reqs, err := e.store.ListRequests(t.Context(), true)
		if err != nil || len(reqs) != 1 || reqs[0].ExpiresAt.Sub(reqs[0].CreatedAt) != 30*time.Minute {
			t.Fatalf("%s: requests = %+v, %v, want one that is valid for 30 minutes", name, reqs, err)
		}
		clk.Advance(29 * time.Minute)
		ask(e)
		if again, err := e.store.ListRequests(t.Context(), false); err != nil || len(again) != 1 {
			t.Errorf("%s after 29 minutes: %d requests, %v, want the same one", name, len(again), err)
		}
		clk.Advance(2 * time.Minute)
		ask(e)
		if r, err := e.store.GetRequest(t.Context(), reqs[0].ID); err != nil || r.State != store.StateExpired {
			t.Errorf("%s after 31 minutes: %s, %v, want expired", name, r.State, err)
		}
	}
}
