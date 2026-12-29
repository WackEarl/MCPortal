package hub

import (
	"context"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/config"
)

// Only a download ends with the request of the bot.
func TestUntilBotLeaves(t *testing.T) {
	for _, kind := range []config.Kind{config.KindDownload, config.KindStdio} {
		request, leave := context.WithCancel(t.Context())
		c := &callCtx{}
		c.info.Config = &config.Server{Kind: kind}
		ctx, cancel := untilBotLeaves(context.WithValue(t.Context(), requestKey{}, request), c)
		if ctx.Err() != nil {
			t.Errorf("%v: ended before the bot left", kind)
		}
		leave()
		if kind == config.KindDownload {
			<-ctx.Done()
		} else if time.Sleep(20 * time.Millisecond); ctx.Err() != nil {
			t.Errorf("%v: ended with the request", kind)
		}
		cancel()
	}
}
