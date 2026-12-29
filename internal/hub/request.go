package hub

import (
	"context"
	"net/http"

	"github.com/WackEarl/mcportal/internal/config"
)

// requestKey is the context key for the context of the HTTP request.
type requestKey struct{}

// keepRequest hands the context of the HTTP request on as a value. The MCP
// library passes only the values of that context on to a call, not its end.
func keepRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestKey{}, r.Context())))
	})
}

// untilBotLeaves ends the context of a call to a download server when the bot
// closes its request: nobody waits for the file any more. Calls to other servers
// run to their end, as before.
func untilBotLeaves(ctx context.Context, c *callCtx) (context.Context, context.CancelFunc) {
	request, ok := ctx.Value(requestKey{}).(context.Context)
	if !ok || c.info.Config.Kind != config.KindDownload {
		return ctx, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(request, cancel)
	return ctx, func() { stop(); cancel() }
}
