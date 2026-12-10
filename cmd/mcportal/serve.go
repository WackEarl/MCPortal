package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/hub"
	"github.com/WackEarl/mcportal/internal/logging"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/upstream"
	"github.com/WackEarl/mcportal/internal/web"
)

// drainTimeout is how long running requests get on SIGTERM before they are
// cancelled. The whole shutdown (drain, closing the servers' sessions,
// closing the store) has to fit into 8 s: a container runtime sends SIGKILL
// after 10 s by default, which would end the process with exit code 137.
const drainTimeout = 5 * time.Second

// newHTTPServer returns the HTTP server. Requests derive their context from
// baseCtx, so that they can be cancelled independently of the signal
// context.
func newHTTPServer(baseCtx context.Context, h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		// Idle keep-alive connections of crashed clients must not live
		// forever. There is no write timeout: /hub answers late.
		IdleTimeout:    2 * time.Minute,
		MaxHeaderBytes: 64 << 10,
		BaseContext:    func(net.Listener) context.Context { return baseCtx },
	}
}

// shutdownServer stops accepting connections and gives running requests
// grace to finish. Afterwards it cancels them (cancelRequests) and cuts the
// remaining connections, so it returns after at most grace plus a moment.
func shutdownServer(ctx context.Context, log *slog.Logger, srv *http.Server, cancelRequests context.CancelFunc, grace time.Duration) {
	// The signal context is cancelled already; shutdown gets its own budget.
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), grace)
	defer cancel()
	if err := srv.Shutdown(drainCtx); err != nil {
		log.Warn("aborting running requests", "error", err.Error())
		cancelRequests()
		_ = srv.Close() // the listener is already closed; remaining connections are cut
	}
}

func serve(ctx context.Context, stderr io.Writer, getenv func(string) string) int {
	settings, err := config.LoadSettings(getenv)
	if err != nil {
		fmt.Fprintln(stderr, "settings:", err)
		return 2
	}
	log := logging.New(stderr, settings.LogLevel)
	if err := runServer(ctx, log, settings); err != nil {
		log.Error("server stopped with an error", "error", err.Error())
		return 1
	}
	return 0
}

// errNoAuth stops serve until bot authentication exists.
var errNoAuth = errors.New("bot authentication is not implemented yet; set MCPORTAL_INSECURE_NO_AUTH=1 to serve /hub without authentication (test setups only)")

func runServer(ctx context.Context, log *slog.Logger, settings *config.Settings) error {
	log.Info("starting", "version", version)
	if !settings.InsecureNoAuth {
		return errNoAuth
	}
	log.Warn("serving /hub WITHOUT authentication (MCPORTAL_INSECURE_NO_AUTH=1)")
	// The watcher's baseline is exactly the content loaded here, so no
	// change between loading and watching is lost.
	watcher := config.NewWatcher(settings.ConfigPath, os.LookupEnv, clock.Real())
	cfg, err := watcher.Load(ctx)
	if err != nil {
		return err
	}
	logConfig(log, cfg)

	db, err := store.Open(ctx, settings.DataDir, clock.Real())
	if err != nil {
		return err
	}
	defer db.Close()

	if settings.ChildUID == nil && os.Geteuid() == 0 {
		log.Warn("MCPORTAL_CHILD_UID/GID are not set: stdio servers run as root with access to MCPortal's data and grants")
	}
	sv := supervisor.New(supervisor.Options{
		Connector: supervisor.Upstream(upstream.NewConnector(upstream.Options{
			Logger: log, Version: version, ChildUID: settings.ChildUID, ChildGID: settings.ChildGID,
		})),
		Store:       db,
		Logger:      log,
		DefaultIdle: time.Duration(settings.IdleMinutes) * time.Minute,
	})
	// The supervisor context outlives the signal context: servers are
	// stopped only after the HTTP server has drained.
	supCtx, stopSupervisor := context.WithCancel(context.WithoutCancel(ctx))
	defer stopSupervisor()
	supDone := make(chan error, 1)
	go func() { supDone <- sv.Run(supCtx, cfg) }()

	hb := hub.New(sv, hub.Options{Logger: log, Version: version, MaxBodyBytes: int64(settings.MaxBodyMB) << 20})
	hb.SetUnlockVisible(cfg.HasUnlock())

	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", web.Livez)
	mux.HandleFunc("GET /health", web.Livez)
	mux.Handle("/hub", hb.Handler())

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", settings.Listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	// Requests get their own base context: on SIGTERM they may finish
	// within drainTimeout and are cancelled only afterwards.
	reqCtx, cancelRequests := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelRequests()
	srv := newHTTPServer(reqCtx, mux)
	log.Info("listening", "addr", ln.Addr().String())

	var wg sync.WaitGroup
	wg.Go(func() {
		_ = watcher.Run(ctx, func(ctx context.Context, c *config.Config) { // ends with ctx
			logConfig(log, c)
			if _, err := sv.Reload(ctx, c); err != nil {
				log.Warn("config reload interrupted", "error", err.Error())
			}
			hb.SetUnlockVisible(c.HasUnlock())
		}, func(_ context.Context, err error) {
			log.Error("config reload failed, keeping the previous config", "error", err.Error())
		})
	})

	serveErr := make(chan error, 1)
	wg.Go(func() { serveErr <- srv.Serve(ln) })

	select {
	case err := <-serveErr:
		stopSupervisor()
		if err := <-supDone; err != nil {
			log.Warn("supervisor stopped with an error", "error", err.Error())
		}
		wg.Wait()
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownServer(ctx, log, srv, cancelRequests, drainTimeout)
	wg.Wait()
	stopSupervisor()
	if err := <-supDone; err != nil {
		log.Warn("supervisor stopped with an error", "error", err.Error())
	}
	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	log.Info("stopped")
	return nil
}

func logConfig(log *slog.Logger, cfg *config.Config) {
	for _, name := range cfg.Names() {
		s := cfg.Servers[name]
		switch {
		case s.Error != "":
			log.Error("server not served", "server", name, "status", "config_error", "error", s.Error)
		case s.Unlock != nil:
			log.Info("locked server", "server", name, "tools", s.Unlock.Tools, "maxMinutes", s.Unlock.MaxMinutes)
		}
	}
	for _, w := range cfg.Warnings {
		log.Warn("config warning", "warning", w)
	}
}
