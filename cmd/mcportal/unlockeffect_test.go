package main

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/unlock"
)

func TestUnlockGrantWithoutEffect(t *testing.T) {
	cfg := writeConfig(t, `{"mcpServers": {"mail": {"command": "x", "unlock": {"maxMinutes": 0}}}}`)
	data := filepath.Join(t.TempDir(), "data")
	getenv := func(k string) string {
		return map[string]string{"MCPORTAL_CONFIG": cfg, "MCPORTAL_DATA": data}[k]
	}
	db, err := store.Open(t.Context(), data, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := unlock.New(unlock.Options{Store: db, Limits: func(string) (int, bool) { return 30, true }})
	le, ok := errors.AsType[*unlock.LockedError](svc.Gate(t.Context(), unlock.Call{Bot: "alpha", Server: "mail", Tool: "send_mail"}))
	if !ok {
		t.Fatal("Gate() did not create a request")
	}
	db.Close()
	var out, errOut bytes.Buffer
	code := run(t.Context(), []string{"unlock", "grant", le.Request.ID, "--minutes", "5"}, strings.NewReader(""), &out, &errOut, getenv)
	if code == 0 || !strings.Contains(errOut.String(), "single calls only") || strings.Contains(out.String(), "granted") {
		t.Errorf("unlock grant = %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}
}
