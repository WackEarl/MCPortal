package main

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/doctor"
	"github.com/WackEarl/mcportal/internal/files"
	"github.com/WackEarl/mcportal/internal/store"
)

// newTransfers returns the store of the files that bots transfer over links, or
// nil if the links are off. What an earlier run left behind is deleted either
// way.
func newTransfers(log *slog.Logger, settings *config.Settings, db *store.Store, authn *auth.Authenticator) (*files.Store, error) {
	dir := files.Dir(settings.DataDir)
	if settings.FileLinksMB == 0 {
		if err := files.Clear(dir); err != nil {
			log.Warn("file links are off; the files of an earlier run could not be deleted", "error", err.Error())
		}
		return nil, nil
	}
	return files.New(files.Options{
		Dir: dir, MaxFile: int64(settings.FileLinksMB) << 20, Logger: log, Guard: authn, Active: db.ClientActive,
		// Without user info, like the unlock links: it is not for the bots.
		URL: doctor.StripUserInfo(settings.PublicURL) + "/files",
		Audit: func(ctx context.Context, e files.Event) error {
			return db.Audit(ctx, store.AuditEntry{
				Actor: e.Bot, Event: e.Name, Bot: e.Bot, Server: e.Server, Tool: e.Tool,
				Detail: fmt.Sprintf("sha256=%s bytes=%d", e.SHA256, e.Size),
			})
		},
	})
}
