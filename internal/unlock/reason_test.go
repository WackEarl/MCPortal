package unlock

import (
	"errors"
	"strings"
	"testing"
)

func TestCleanReason(t *testing.T) {
	long := strings.Repeat("ä", MaxReasonRunes)
	tests := []struct {
		name, in, want string
		bad            bool
	}{
		{"none", "", "", false},
		{"blank is none", " \t ", "", false},
		{"trimmed", "  send the weekly report  ", "send the weekly report", false},
		{"exactly the limit in characters", long, long, false},
		{"over the limit", long + "x", "", true},
		{"line break", "first\nsecond", "", true},
		{"carriage return", "a\rb", "", true},
		{"tab inside", "a\tb", "", true},
		{"NUL", "a\x00b", "", true},
		{"escape sequence", "\x1b[31mred", "", true},
		{"invalid UTF-8", "a\xffb", "", true},
		{"markup is text, not refused", "<script>alert(1)</script>", "<script>alert(1)</script>", false},
		{"direction override is kept for display escaping", "a\u202eb", "a\u202eb", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := CleanReason(tt.in)
			if tt.bad {
				if !errors.Is(err, ErrNotAllowed) {
					t.Fatalf("CleanReason() = %q, %v, want ErrNotAllowed", got, err)
				}
				if tt.in != "" && strings.Contains(err.Error(), strings.TrimSpace(tt.in)) {
					t.Errorf("the error repeats the text: %v", err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("CleanReason() = %q, %v, want %q", got, err, tt.want)
			}
		})
	}
}

// The reason is kept with a new request and handed to the approval service;
// a refused reason creates no request.
func TestRequestUnlockKeepsTheReason(t *testing.T) {
	e := newEnv(t, true)
	ctx := t.Context()
	minutes := 10

	if st, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send", Minutes: &minutes, Reason: strings.Repeat("x", MaxReasonRunes+1)}); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("RequestUnlock(too long reason) = %+v, %v, want ErrNotAllowed", st, err)
	}
	if got, err := e.st.ListRequests(ctx, true); err != nil || len(got) != 0 {
		t.Fatalf("open requests after the refused reason = %+v, %v, want none", got, err)
	}

	st, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send", Minutes: &minutes, Reason: "  weekly report  "})
	if err != nil || st.Request.Reason != "weekly report" {
		t.Fatalf("RequestUnlock() = %+v, %v, want the trimmed reason", st.Request, err)
	}
	stored, err := e.st.GetRequest(ctx, st.Request.ID)
	if err != nil || stored.Reason != "weekly report" {
		t.Errorf("stored request = %+v, %v, want the reason", stored, err)
	}
	if len(e.appr.requests) != 1 || e.appr.requests[0].Reason != "weekly report" {
		t.Errorf("approval requests = %+v, want one with the reason", e.appr.requests)
	}

	// An open request stays as it is: a later reason does not replace it.
	again, err := e.svc.RequestUnlock(ctx, Ask{Bot: "alpha", Server: "mail", Tool: "send", Minutes: &minutes, Reason: "something else"})
	if err != nil || again.Request.ID != st.Request.ID || again.Request.Reason != "weekly report" {
		t.Errorf("second RequestUnlock() = %+v, %v, want the open request with its first reason", again.Request, err)
	}
}

// A request without a reason has none, also one made by a locked call.
func TestRequestWithoutReasonHasNone(t *testing.T) {
	e := newEnv(t, true)
	le, ok := errors.AsType[*LockedError](e.svc.Gate(t.Context(), Call{Bot: "alpha", Server: "mail", Tool: "send", Args: []byte("{}")}))
	if !ok || le.Request.Reason != "" {
		t.Fatalf("Gate() = %+v, want a request without reason", le)
	}
}

func TestQuoteForDisplay(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"plain", "send the report", "send the report"},
		{"double quote", `a"b`, `a\"b`},
		{"backslash", `a\b`, `a\\b`},
		{"both", `a\"b`, `a\\\"b`},
		{"invisible character is written out", "a\u202eb\u200bc", `a\u202eb\u200bc`},
		{"a typed escape differs from a real character", `a\u202eb`, `a\\u202eb`},
		{"markup stays text", "<b>x</b>", "<b>x</b>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := QuoteForDisplay(tt.in); got != tt.want {
				t.Errorf("QuoteForDisplay(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
	if got := QuoteForDisplay("a\u202eb"); got == QuoteForDisplay(`a\u202eb`) {
		t.Errorf("a real direction override and its typed escape look the same: %q", got)
	}
}

// A character beyond U+FFFF is written with eight digits, so that it cannot be
// mistaken for a character of the basic plane followed by a digit.
func TestEscapeInvisibleBeyondTheBasicPlane(t *testing.T) {
	for in, want := range map[string]string{
		"a\U000e0041b": `a\U000e0041b`, // tag letter A
		"a\U000e0001b": `a\U000e0001b`, // language tag
		"1\U000e00011": `1\U000e00011`,
	} {
		if got := EscapeInvisible(in); got != want {
			t.Errorf("EscapeInvisible(%q) = %q, want %q", in, got, want)
		}
	}
	if EscapeInvisible("\U000e00011") == EscapeInvisible("\x01") {
		t.Error("an astral character and a control character look the same")
	}
}
