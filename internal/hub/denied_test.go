package hub

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/unlock"
)

// A one-time denial notice reaches the bot as code denied with the time.
func TestUnlockErrorDenied(t *testing.T) {
	e := newEnv(t, nil)
	at := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	err := fmt.Errorf("gate: %w", &unlock.DeniedError{At: at})
	te := e.hub.unlockError(t.Context(), ToolCallTool, "mail", err)
	if te == nil || te.code != CodeDenied || !strings.Contains(te.msg, "2026-12-12T09:00:00Z") || !strings.Contains(te.msg, "calling again creates a new request") {
		t.Errorf("unlockError(DeniedError) = %+v, want code denied with the time and the next step", te)
	}
}
