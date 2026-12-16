package e2e

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

// A saved action that a client submitted and an approver reviewed. Its one
// part is the harmless call of the unlock action.
const savedActionDefinition = `{
  "id": "e2e-a1",
  "title": "E2E: saved action",
  "description": "A saved action of the end-to-end tests.",
  "parts": [
    {"id": "confirm", "title": "Confirm", "purpose": "Harmless read-only call to MCPortal",
     "category": "safe", "executor": "mcportal", "language": "http", "code": "call health"}
  ]
}`

// Scenario 5, A1 (Vikunja #388): an approval that is still open when its
// action is disabled must not run the action afterwards (SPEC 3.1: "a disabled
// action cannot be started").
func TestS05DisabledActionCannotBeApprovedAndRun(t *testing.T) {
	ap := loginApprover(t)
	saver := newBearerClient(t, secret(t, "approk_saver_token"))

	sub := saver.must(http.MethodPost, "/api/v1/action-submissions", savedActionDefinition).JSON()
	subID, _ := sub["submission_id"].(string)
	if subID == "" {
		t.Fatalf("no submission id: %v", sub)
	}
	ap.must(http.MethodPost, "/api/v1/action-submissions/"+subID+"/approve", map[string]any{})

	run := saver.must(http.MethodPost, "/api/v1/actions/e2e-a1/runs", map[string]any{"params": map[string]any{}, "reason": "E2E A1"}).JSON()
	runID, _ := run["run_id"].(string)
	if runID == "" || run["state"] != "pending_approval" {
		t.Fatalf("the run of the saved action: %v", run)
	}
	approvalURL, _ := run["approval_url"].(string)
	if approvalURL == "" {
		t.Fatalf("no approval URL: %v", run)
	}

	// The action is disabled while its run waits for an approval.
	ap.must(http.MethodPost, "/api/v1/actions/e2e-a1/disable", map[string]any{})
	t.Cleanup(func() { ap.do(http.MethodPost, "/api/v1/runs/"+runID+"/cancel", map[string]any{}) })

	// A new request is refused.
	if r := saver.do(http.MethodPost, "/api/v1/actions/e2e-a1/runs", map[string]any{"params": map[string]any{}, "reason": "E2E A1 again"}); r.Status/100 == 2 {
		t.Fatalf("a run of a disabled action was accepted: %d %s", r.Status, clip(string(r.Body), 200))
	}

	knownIssue(t, "#388 (A1)", "an open approval of a disabled action is no longer approvable", func() error {
		r := ap.approve(approvalURL)
		defer func() { t.Logf("approve after disable: %d %s", r.Status, r.ErrorCode()) }()
		if r.Status/100 != 2 {
			return nil // refused, as intended
		}
		// Accepted: the run must at least not start.
		time.Sleep(3 * time.Second)
		state, _ := ap.must(http.MethodGet, "/api/v1/runs/"+runID, nil).JSON()["run"].(map[string]any)["state"].(string)
		if state == "succeeded" || state == "running" {
			return fmt.Errorf("the approval of a disabled action was accepted and the run is %s", state)
		}
		return nil
	})
}
