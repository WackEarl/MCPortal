package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

type fakeApprovalReader struct {
	approval string
	err      error
}

func (f fakeApprovalReader) Action() string { return "mcportal-unlock" }
func (f fakeApprovalReader) ActionApproval(context.Context) (string, error) {
	return f.approval, f.err
}

func TestCheckApprokActionWarnsWithoutRequiredApproval(t *testing.T) {
	tests := []struct {
		name     string
		reader   fakeApprovalReader
		wantWarn bool
	}{
		{name: "required", reader: fakeApprovalReader{approval: "required"}},
		{name: "none", reader: fakeApprovalReader{approval: "none"}, wantWarn: true},
		{name: "disabled", reader: fakeApprovalReader{approval: "disabled"}, wantWarn: true},
		{name: "not readable", reader: fakeApprovalReader{err: errors.New("HTTP 403")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			checkApprokAction(t.Context(), slog.New(slog.NewTextHandler(&buf, nil)), tt.reader)
			if got := strings.Contains(buf.String(), "level=WARN"); got != tt.wantWarn {
				t.Errorf("checkApprokAction(%+v) warned = %v, want %v; log: %s", tt.reader, got, tt.wantWarn, buf.String())
			}
		})
	}
}
