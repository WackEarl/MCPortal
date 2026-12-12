package supervisor

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// lockedBuffer collects log output written by the actor goroutine.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestPingFailureLogsItsReason(t *testing.T) {
	var logs lockedBuffer
	h := newHarness(t, httpCfg, func(o *Options) {
		o.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	})
	h.waitStatus("h", StatusUp)
	failing := errBoom
	h.conn.last(t).pingErr.Store(&failing)
	if !h.clock.WaitForTimers(1, 5*time.Second) {
		t.Fatal("ping timer not armed")
	}
	h.clock.Advance(time.Minute)
	eventually(t, "ping failure in the log", func() bool { return strings.Contains(logs.String(), "ping failed") })
	var line string
	for l := range strings.SplitSeq(logs.String(), "\n") {
		if strings.Contains(l, "ping failed") {
			line = l
		}
	}
	if !strings.Contains(line, "boom") {
		t.Errorf("log line of a failed ping = %q, want the reason %q in it", line, "boom")
	}
}
