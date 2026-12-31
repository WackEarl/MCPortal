// Package approkfake is an in-process approk for tests: it accepts run
// requests for one action, serves GET /api/v1/runs/{id} and sends signed
// callbacks like approk does.
package approkfake

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/WackEarl/mcportal/internal/approk"
)

// Token is the API token the fake accepts.
const Token = "test-approk-token"

// Run is a run in the fake.
type Run struct {
	ID        string
	Action    string
	Params    map[string]string
	State     string
	CreatedAt time.Time
	// NoApproval marks a run that needs no approval (an action set to
	// "approval: none"): it has no approval record.
	NoApproval bool
}

// Fake is the fake approk server.
type Fake struct {
	*httptest.Server
	Action string

	mu     sync.Mutex
	runs   map[string]*Run
	bodies [][]byte // raw run requests, for leak checks
	Now    func() time.Time
	Fail   bool // answer 503 to everything
	// NoCancelRight answers 403 to cancel, like a client without the right.
	NoCancelRight bool
	cancels       []string
	Callback      string
	Secret        string
	// ActionApproval is the approval setting the fake reports for its
	// action; default "required".
	ActionApproval string
	// NoArgumentsParam makes the action one from before the optional
	// "arguments" parameter: approk then refuses it as an unknown parameter.
	NoArgumentsParam bool
	// NoRequestParam does the same for the optional "request" parameter.
	NoRequestParam bool
	// NoToolsParam does the same for the optional "tools" parameter.
	NoToolsParam bool
	posts        int
}

var (
	name = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	// tools is the list of a request for several tools. approk also sets the
	// empty default of the parameter, which the fake leaves out.
	tools = regexp.MustCompile(`^([A-Za-z0-9_.-]{1,128}(, [A-Za-z0-9_.-]{1,128}){0,7})?$`)
	tool  = regexp.MustCompile(`^[A-Za-z0-9_.*-]{0,128}$`)
	code  = regexp.MustCompile(`^[A-HJ-NP-Z2-9]{6}$`)

	request = regexp.MustCompile(`^[A-Za-z0-9-]{0,64}$`)
)

// New starts a fake with the given unlock action.
func New(action string) *Fake {
	f := &Fake{Action: action, runs: map[string]*Run{}, Now: time.Now}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/actions/{id}/runs", f.requestRun)
	mux.HandleFunc("GET /api/v1/runs/{id}", f.getRun)
	mux.HandleFunc("GET /api/v1/actions/{id}", f.getAction)
	mux.HandleFunc("POST /api/v1/runs/{id}/cancel", f.cancelRun)
	f.Server = httptest.NewServer(f.auth(mux))
	return f
}

func (f *Fake) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		fail := f.Fail
		f.mu.Unlock()
		if fail {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "down", "code": "internal"})
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+Token {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized", "code": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func newID() string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// hasParam reports whether the fake's unlock action has the parameter.
func (f *Fake) hasParam(name string) bool {
	switch name {
	case "server", "minutes", "tool", "code", "bot":
		return true
	case "tools":
		return !f.NoToolsParam
	case "arguments":
		return !f.NoArgumentsParam
	case "request":
		return !f.NoRequestParam
	}
	return false
}

// requestRun checks the parameters like approk's action definition does
// (types, patterns, ranges, no unknown parameters).
func (f *Fake) requestRun(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.posts++
	f.mu.Unlock()
	if r.PathValue("id") != f.Action {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such action", "code": "not_found"})
		return
	}
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r.Body)
	var req struct {
		Params map[string]any `json:"params"`
		Reason string         `json:"reason"`
	}
	if err := json.Unmarshal(buf.Bytes(), &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json", "code": "bad_request"})
		return
	}
	params := map[string]string{}
	bad := func(problems ...string) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid", "code": "validation_failed", "details": problems})
	}
	// Like approk, name every unknown parameter in one answer.
	var unknown []string
	for k := range req.Params {
		if !f.hasParam(k) {
			unknown = append(unknown, fmt.Sprintf("unknown parameter %q", k))
		}
	}
	if len(unknown) > 0 {
		bad(unknown...)
		return
	}
	for k, v := range req.Params {
		switch k {
		case "server", "bot", "tool", "tools", "code", "request":
			s, ok := v.(string)
			pat := map[string]*regexp.Regexp{"server": name, "bot": name, "tool": tool, "tools": tools, "code": code, "request": request}[k]
			if !ok || !pat.MatchString(s) {
				bad(k)
				return
			}
			params[k] = s
		case "minutes":
			n, ok := v.(float64)
			if !ok || n != float64(int(n)) || n < 0 || n > 240 {
				bad(k)
				return
			}
			params[k] = strconv.Itoa(int(n))
		case "arguments":
			s, ok := v.(string)
			if !ok || utf8.RuneCountInString(s) > 8192 {
				bad(k)
				return
			}
			params[k] = s
		}
	}
	for _, k := range []string{"server", "minutes", "code", "bot"} {
		if _, ok := params[k]; !ok {
			bad(k)
			return
		}
	}
	if _, ok := params["tool"]; !ok {
		params["tool"] = ""
	}
	if _, ok := params["arguments"]; !ok && !f.NoArgumentsParam {
		params["arguments"] = "" // the default of the parameter
	}
	f.mu.Lock()
	run := &Run{ID: newID(), Action: f.Action, Params: params, State: "pending_approval", CreatedAt: f.Now().UTC()}
	f.runs[run.ID] = run
	f.bodies = append(f.bodies, buf.Bytes())
	f.mu.Unlock()
	writeJSON(w, http.StatusCreated, map[string]any{
		"run_id": run.ID, "state": run.State, "approval_url": f.URL + "/approvals/" + run.ID, "warnings": []string{},
	})
}

func (f *Fake) getRun(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	run, ok := f.runs[r.PathValue("id")]
	var out map[string]any
	if ok {
		out = map[string]any{"run": map[string]any{
			"id": run.ID, "action_id": run.Action, "kind": "fixed", "params": run.Params, "state": run.State,
			"created_at": run.CreatedAt, "started_at": time.Time{}, "finished_at": time.Time{}, "parts": []any{},
		}}
		if !run.NoApproval {
			out["approval"] = approvalOf(run)
		}
	}
	f.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found", "code": "not_found"})
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// approvalOf is the approval record approk keeps for a run: approved by a
// person once the run is past its approval, denied when it was denied.
func approvalOf(run *Run) map[string]any {
	ap := map[string]any{"id": "ap-" + run.ID, "run_id": run.ID, "state": "pending"}
	switch run.State {
	case "succeeded", "running", "queued":
		ap["state"], ap["decided_by"] = "approved", "user:operator"
	case "denied":
		ap["state"], ap["decided_by"] = "denied", "user:operator"
	}
	return ap
}

func (f *Fake) getAction(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("id") != f.Action {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such action", "code": "not_found"})
		return
	}
	f.mu.Lock()
	approval := f.ActionApproval
	f.mu.Unlock()
	if approval == "" {
		approval = "required"
	}
	writeJSON(w, http.StatusOK, map[string]any{"summary": map[string]any{"id": f.Action, "approval": approval}})
}

// SetActionApproval changes the approval setting the fake reports for its
// action.
func (f *Fake) SetActionApproval(v string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ActionApproval = v
}

// SetNoApproval makes the run one that needs no approval: it has no
// approval record, like a run of an action set to "approval: none".
func (f *Fake) SetNoApproval(runID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.runs[runID]; ok {
		r.NoApproval = true
	}
}

// cancelRun is approk's cancel: open runs become cancelled (202), runs that
// are over answer 409, unknown ones 404, a client without the right 403.
func (f *Fake) cancelRun(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	run, ok := f.runs[r.PathValue("id")]
	forbidden := f.NoCancelRight
	status := http.StatusAccepted
	switch {
	case forbidden:
		status = http.StatusForbidden
	case !ok:
		status = http.StatusNotFound
	case run.State != "pending_approval" && run.State != "dry_run" && run.State != "queued" && run.State != "running":
		status = http.StatusConflict
	default:
		run.State = "cancelled"
		f.cancels = append(f.cancels, run.ID)
	}
	f.mu.Unlock()
	switch status {
	case http.StatusAccepted:
		writeJSON(w, status, map[string]string{"status": "cancel requested"})
	case http.StatusForbidden:
		writeJSON(w, status, map[string]string{"error": "forbidden", "code": "forbidden"})
	case http.StatusNotFound:
		writeJSON(w, status, map[string]string{"error": "not found", "code": "not_found"})
	default:
		writeJSON(w, status, map[string]string{"error": "run is final", "code": "conflict"})
	}
}

// Cancelled returns the IDs of the runs that were cancelled.
func (f *Fake) Cancelled() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cancels...)
}

// SetNoCancelRight makes cancel answer 403.
func (f *Fake) SetNoCancelRight(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.NoCancelRight = v
}

// SetFail makes every API call fail with 503.
func (f *Fake) SetFail(fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Fail = fail
}

// Runs returns copies of all runs.
func (f *Fake) Runs() []Run {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Run, 0, len(f.runs))
	for _, r := range f.runs {
		out = append(out, *r)
	}
	return out
}

// Posts returns how many runs were requested, refused ones included.
func (f *Fake) Posts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.posts
}

// Bodies returns the raw bodies of all run requests.
func (f *Fake) Bodies() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.bodies...)
}

// SetState changes a run's state (and optionally a parameter, to simulate
// tampering).
func (f *Fake) SetState(runID, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.runs[runID]; ok {
		r.State = state
	}
}

// SetParam changes a parameter of a run.
func (f *Fake) SetParam(runID, key, value string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.runs[runID]; ok {
		r.Params[key] = value
	}
}

// Notify sends a signed callback for the run to f.Callback, like approk.
// It returns the HTTP status and the delivery ID.
func (f *Fake) Notify(ctx context.Context, runID, event string) (int, string, error) {
	f.mu.Lock()
	run, ok := f.runs[runID]
	state := ""
	if ok {
		state = run.State
	}
	f.mu.Unlock()
	delivery := newID()
	body, err := json.Marshal(map[string]any{
		"source": "approk", "event": event, "delivery_id": delivery, "run_id": runID,
		"action": f.Action, "kind": "fixed", "state": state,
	})
	if err != nil {
		return 0, "", err
	}
	status, err := f.Deliver(ctx, body, delivery, event, f.Now())
	return status, delivery, err
}

// Deliver posts a raw callback body signed at time t.
func (f *Fake) Deliver(ctx context.Context, body []byte, delivery, event string, t time.Time) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.Callback, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(approk.HeaderSignature, approk.Sign(f.Secret, t, body))
	req.Header.Set(approk.HeaderDelivery, delivery)
	req.Header.Set(approk.HeaderEvent, event)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("deliver callback: %w", err)
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}
