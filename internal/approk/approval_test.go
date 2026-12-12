package approk_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/WackEarl/mcportal/internal/approk"
	"github.com/WackEarl/mcportal/internal/unlock"
)

// A run that succeeded counts as approved only if it carries an approval that
// a person gave. A run of an action set to "approval: none" succeeds without
// any approval; it must not unlock anything.
func TestReconcileRequiresAnApprovalByAPerson(t *testing.T) {
	tests := []struct {
		name     string
		approval string // JSON of the "approval" field, "" for none
		want     unlock.Decision
	}{
		{name: "no approval record", approval: "", want: unlock.Ended},
		{name: "approval still pending", approval: `{"state":"pending"}`, want: unlock.Ended},
		{name: "approved without decided_by", approval: `{"state":"approved"}`, want: unlock.Ended},
		{name: "approved but not by a person", approval: `{"state":"approved","decided_by":"client:mcportal"}`, want: unlock.Ended},
		{name: "decided_by is only the prefix", approval: `{"state":"approved","decided_by":"user:"}`, want: unlock.Ended},
		{name: "denied", approval: `{"state":"denied","decided_by":"user:operator"}`, want: unlock.Ended},
		{name: "approved by a person", approval: `{"state":"approved","decided_by":"user:operator"}`, want: unlock.Approved},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := `{"run":{"id":"r1","action_id":"mcportal-unlock","kind":"fixed","state":"succeeded","params":{},"created_at":"2026-12-10T12:00:00Z"}`
			if tt.approval != "" {
				body += `,"approval":` + tt.approval
			}
			body += "}"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()
			c, err := approk.New(approk.Options{BaseURL: srv.URL, Token: "t"})
			if err != nil {
				t.Fatal(err)
			}
			out, err := c.Reconcile(t.Context(), unlock.RunRef{ID: "r1"})
			if err != nil || out.Decision != tt.want {
				t.Errorf("Reconcile(succeeded, approval=%q) = %v, %v; want decision %v", tt.approval, out.Decision, err, tt.want)
			}
		})
	}
}

// End to end with the fake: the run of an action without approval succeeds,
// the callback and the poll both read it back, and nothing is unlocked.
func TestRunWithoutApprovalGrantsNothing(t *testing.T) {
	e := newEnv(t)
	r := e.request(t)
	e.fake.SetNoApproval(r.RunID)
	e.fake.SetState(r.RunID, "succeeded")
	if status, _, _ := e.fake.Notify(t.Context(), r.RunID, "run_finished"); status != http.StatusOK {
		t.Fatalf("callback status = %d, want 200", status)
	}
	e.tick(t)
	if granted(t, e) {
		t.Error("a run that succeeded without an approval unlocked the server")
	}
	got, err := e.st.GetRequest(t.Context(), r.ID)
	if err != nil || got.State == "granted" {
		t.Errorf("request = %+v, %v; want it ended without a grant", got, err)
	}
}

func TestActionApprovalIsReadFromApprok(t *testing.T) {
	e := newEnv(t)
	for _, want := range []string{"required", "none"} {
		e.fake.SetActionApproval(want)
		if got, err := e.client.ActionApproval(t.Context()); err != nil || got != want {
			t.Errorf("ActionApproval() = %q, %v; want %q", got, err, want)
		}
	}
}
