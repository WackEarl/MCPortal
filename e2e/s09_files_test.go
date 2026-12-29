package e2e

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// Scenario 9: a file goes through a locked call. The approver decides on its
// hash and size, and the tool gets its content as base64.
func TestS09FileInALockedCall(t *testing.T) {
	b := newBot(t, 22)
	tools, err := b.cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	has := false
	for _, tool := range tools.Tools {
		has = has || tool.Name == "create_upload"
	}
	if !has {
		t.Skip("this version of MCPortal has no file links")
	}
	ap := loginApprover(t)

	const content = "s09 the content of the file"
	up := b.meta("create_upload", nil)
	s := func(k string) string { v, _ := up.Data[k].(string); return v }
	put := func() (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), s("method"), stack.mcportal+"/files", strings.NewReader(content))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", s("authorization"))
		req.Header.Set("X-Forwarded-For", freshIP())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out struct{ File string }
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out.File
	}
	status, ref := put()
	if status != http.StatusCreated || !strings.HasPrefix(ref, "mcportal-file:sha256:") {
		t.Fatalf("upload = %d, reference %q", status, ref)
	}
	if status, _ := put(); status != http.StatusUnauthorized {
		t.Errorf("a second upload with the same token = %d, want 401", status)
	}

	u := mustLocked(t, b.echo(ref))
	if args, _ := ap.approval(u.ApprovalURL).Params["arguments"].(string); args != `{"text":"`+ref+`"}` {
		t.Errorf("the approver does not see the reference: %q", args)
	}
	ap.mustApprove(u.ApprovalURL)
	if r := b.waitEcho(ref); r.Text != base64.StdEncoding.EncodeToString([]byte(content)) {
		t.Errorf("the tool received %q", clip(r.Text, 300))
	}
}
