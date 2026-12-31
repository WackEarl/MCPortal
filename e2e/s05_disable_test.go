package e2e

import (
	"net/http"
	"testing"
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

	if r := ap.approve(approvalURL); r.Status != http.StatusConflict {
		t.Fatalf("approve after disable: %d %s, want 409", r.Status, clip(string(r.Body), 200))
	}
}
