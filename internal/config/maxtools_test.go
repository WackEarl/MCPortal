package config

import (
	"strings"
	"testing"
)

func TestMaxTools(t *testing.T) {
	for unlock, want := range map[string]int{
		`true`:                             8,
		`{}`:                               8,
		`{"maxMinutes": 30}`:               8,
		`{"maxTools": 1}`:                  1,
		`{"maxTools": 3, "tools": ["a*"]}`: 3,
		`{"maxTools": 8}`:                  8,
	} {
		s := parseUnlockServer(t, unlock)
		if s.Error != "" {
			t.Errorf("unlock %s: Error = %q, want none", unlock, s.Error)
			continue
		}
		if got := s.Unlock.ToolLimit(); got != want {
			t.Errorf("unlock %s: ToolLimit = %d, want %d", unlock, got, want)
		}
	}
}

// Any other value puts the server out of service, also null.
func TestMaxToolsRefused(t *testing.T) {
	for _, value := range []string{`0`, `9`, `-1`, `"2"`, `null`, `1.5`, `true`, `[]`} {
		s := parseUnlockServer(t, `{"maxTools": `+value+`}`)
		if !strings.Contains(s.Error, `"maxTools" must be a number between 1 and 8`) {
			t.Errorf("maxTools %s: Error = %q, want the allowed range", value, s.Error)
		}
	}
	for _, name := range []string{"maxTools", "max_tools", "maxtools"} {
		s := parseWithKey(t, name, `2`)
		if !strings.Contains(s.Error, `it belongs inside "unlock"`) {
			t.Errorf("%q on the server: Error = %q, want the place where it belongs", name, s.Error)
		}
	}
}

// A reload has to see a changed maxTools, and nothing when only the default is
// written out.
func TestMaxToolsDiff(t *testing.T) {
	plain, eight, two := parseUnlockServer(t, `{}`).Unlock, parseUnlockServer(t, `{"maxTools": 8}`).Unlock, parseUnlockServer(t, `{"maxTools": 2}`).Unlock
	if !unlockEqual(plain, eight) {
		t.Error("the written out default counts as a change")
	}
	if unlockEqual(plain, two) {
		t.Error("a lowered maxTools is no change")
	}
}
