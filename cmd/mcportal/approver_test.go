package main

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/WackEarl/mcportal/internal/config"
)

// A locked server whose name approk's unlock action would refuse is named in
// the start log; names it accepts, and servers that are not locked, are not.
func TestNewApproverWarnsAboutServerNamesApprokRefuses(t *testing.T) {
	cfg, err := config.Parse([]byte(`{"mcpServers": {
		"Mail":   {"command": "x", "unlock": true},
		"mail-2": {"command": "x", "unlock": true},
		"Open":   {"command": "x"}}}`), os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	ap, err := newApprover(log, &config.Settings{ApprokURL: "https://approk.example.com", ApprokToken: "t"}, cfg)
	if err != nil || ap == nil {
		t.Fatalf("newApprover() = %v, %v", ap, err)
	}
	out := logs.String()
	if !strings.Contains(out, "server=Mail") {
		t.Errorf("log lacks a warning for the locked server Mail:\n%s", out)
	}
	for _, name := range []string{"server=mail-2", "server=Open"} {
		if strings.Contains(out, name) {
			t.Errorf("log warns about %s, which approk accepts or which is not locked:\n%s", name, out)
		}
	}
}
