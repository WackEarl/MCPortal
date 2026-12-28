package upstream

import (
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/testutil/fakedocker"
)

// The start budget is never the lifetime of the session.
func TestStartBudgetIsNotTheSessionLifetime(t *testing.T) {
	d := fakedocker.New(t)
	d.AddImage(sandboxImage)
	for name, tc := range map[string]struct {
		srv  *config.Server
		opts Options
	}{
		"stdio":  {stdioServer(nil), Options{Lookup: testLookup}},
		"docker": {sandboxServer(), sandboxOpts(d)},
	} {
		t.Run(name, func(t *testing.T) {
			const budget = 3 * time.Second
			start := time.Now()
			s, err := NewConnector(tc.opts).Connect(t.Context(), tc.srv, budget)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close(t.Context()) }()
			time.Sleep(time.Until(start.Add(budget + 500*time.Millisecond)))
			res, err := s.Call(t.Context(), "echo", map[string]any{"text": "hi"}, 5*time.Second)
			if err != nil || resultText(t, res) != "hi" {
				t.Errorf("Call() after the start budget = %v, %v", res, err)
			}
		})
	}
}
