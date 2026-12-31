package e2e

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1" // RFC 6238 specifies HMAC-SHA1
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeIPs hands out client addresses for X-Forwarded-For. approk and MCPortal
// trust the proxy ranges of the stack, so every scenario can have its own
// address and a login lockout in one cannot lock the next.
var fakeIPs atomic.Int64

func freshIP() string {
	n := fakeIPs.Add(1)
	return fmt.Sprintf("10.77.%d.%d", (n>>8)&0xff, n&0xff)
}

// apiResult is the answer of one request.
type apiResult struct {
	Status int
	Body   []byte
	Header http.Header
}

// JSON decodes the body into a generic map; a body that is not an object gives
// an empty map.
func (r apiResult) JSON() map[string]any {
	var m map[string]any
	_ = json.Unmarshal(r.Body, &m)
	if m == nil {
		m = map[string]any{}
	}
	return m
}

// ErrorCode is the `code` of approk's error body.
func (r apiResult) ErrorCode() string {
	s, _ := r.JSON()["code"].(string)
	return s
}

// apiClient talks to approk's REST API, either as a signed-in user (cookie and
// CSRF token) or as an API client (bearer token).
type apiClient struct {
	t      testing.TB
	base   string
	hc     *http.Client
	csrf   string
	bearer string
	ip     string
}

func newAPIClient(tb testing.TB) *apiClient {
	tb.Helper()
	jar, _ := cookiejar.New(nil)
	return &apiClient{t: tb, base: stack.approk, hc: &http.Client{Jar: jar, Timeout: 30 * time.Second}, ip: freshIP()}
}

func newBearerClient(tb testing.TB, token string) *apiClient {
	tb.Helper()
	c := newAPIClient(tb)
	c.bearer = token
	return c
}

// do sends a request. body is encoded as JSON unless it is nil, a string
// (sent as it is) or a []byte.
func (c *apiClient) do(method, p string, body any) apiResult {
	c.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	case []byte:
		rd = bytes.NewReader(b)
	default:
		enc, err := json.Marshal(b)
		if err != nil {
			c.t.Fatal(err)
		}
		rd = bytes.NewReader(enc)
	}
	// Not t.Context(): a request in a cleanup function must still work.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.base+p, rd)
	if err != nil {
		c.t.Fatal(err)
	}
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.csrf != "" && method != http.MethodGet {
		req.Header.Set("X-CSRF-Token", c.csrf)
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	req.Header.Set("X-Forwarded-For", c.ip)
	resp, err := c.hc.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, p, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		c.t.Fatalf("%s %s: reading the answer: %v", method, p, err)
	}
	return apiResult{Status: resp.StatusCode, Body: data, Header: resp.Header}
}

// must fails the test unless the answer has a 2xx status.
func (c *apiClient) must(method, p string, body any) apiResult {
	c.t.Helper()
	r := c.do(method, p, body)
	if r.Status/100 != 2 {
		c.t.Fatalf("%s %s = %d: %s", method, p, r.Status, clip(string(r.Body), 400))
	}
	return r
}

// login signs in. It returns the answer; on success the client keeps the
// session and the CSRF token.
func (c *apiClient) login(user, password, totp string) apiResult {
	c.t.Helper()
	body := map[string]any{"username": user, "password": password}
	if totp != "" {
		body["totp"] = totp
	}
	r := c.do(http.MethodPost, "/api/v1/auth/login", body)
	if r.Status == http.StatusOK {
		c.csrf, _ = r.JSON()["csrf_token"].(string)
	}
	return r
}

var (
	approverOnce sync.Once
	approverBase *apiClient
)

// loginApprover returns a client with the session of the approver (no second
// factor). The session is shared by the scenarios: every login counts towards
// the limits of the login, and the scenarios of the login test those limits.
func loginApprover(tb testing.TB) *apiClient {
	tb.Helper()
	approverOnce.Do(func() {
		c := newAPIClient(tb)
		if r := c.login("approver", secret(tb, "approk_approver_password"), ""); r.Status != http.StatusOK || c.csrf == "" {
			tb.Fatalf("approver login: %d %s", r.Status, clip(string(r.Body), 300))
		}
		approverBase = c
	})
	if approverBase == nil {
		tb.Fatal("the approver login failed in an earlier scenario")
	}
	cp := *approverBase
	cp.t = tb
	return &cp
}

// approvalID is the id at the end of the approval URL that MCPortal hands a bot.
func approvalID(approvalURL string) string { return path.Base(strings.TrimRight(approvalURL, "/")) }

// approve approves an unlock run the way the page does: the category of its one
// part confirmed.
func (c *apiClient) approve(approvalURL string) apiResult {
	c.t.Helper()
	return c.do(http.MethodPost, "/api/v1/approvals/"+approvalID(approvalURL)+"/approve", map[string]any{"categories": map[string]string{"confirm": "safe"}})
}

func (c *apiClient) mustApprove(approvalURL string) {
	c.t.Helper()
	if r := c.approve(approvalURL); r.Status/100 != 2 {
		c.t.Fatalf("approve %s = %d: %s", approvalID(approvalURL), r.Status, clip(string(r.Body), 400))
	}
}

func (c *apiClient) deny(approvalURL, reason string) apiResult {
	c.t.Helper()
	return c.do(http.MethodPost, "/api/v1/approvals/"+approvalID(approvalURL)+"/deny", map[string]any{"reason": reason})
}

// approvalInfo is what approk reports about an approval and its run.
type approvalInfo struct {
	State, RunID, RunState, Reason string
	Params                         map[string]any
}

// approval reads an approval by the URL that MCPortal handed the bot.
func (c *apiClient) approval(approvalURL string) approvalInfo {
	c.t.Helper()
	j := c.must(http.MethodGet, "/api/v1/approvals/"+approvalID(approvalURL), nil).JSON()
	str := func(m map[string]any, k string) string { v, _ := m[k].(string); return v }
	a, _ := j["approval"].(map[string]any)
	run, _ := j["run"].(map[string]any)
	params, _ := run["params"].(map[string]any)
	return approvalInfo{State: str(a, "state"), RunID: str(a, "run_id"), RunState: str(run, "state"), Reason: str(run, "reason"), Params: params}
}

// totpCode is the RFC 6238 code (SHA-1, six digits, 30 seconds) of a base32
// secret for the time at.
func totpCode(secret string, at time.Time) string {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(strings.ReplaceAll(secret, " ", "")))
	if err != nil {
		panic("e2e: TOTP secret is not base32: " + err.Error())
	}
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(at.Unix()/30)) // time is positive
	mac := hmac.New(sha1.New, key)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	n := (binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff) % 1_000_000
	code := fmt.Sprintf("%06d", n)
	rememberCode(code)
	return code
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}
