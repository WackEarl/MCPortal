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
	"github.com/WackEarl/mcportal/internal/logging"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/web"
)

// drainTimeout is how long running requests get on shutdown; the rest of
// the shutdown must fit into the 15 s a container runtime waits before
// SIGKILL.
const drainTimeout = 10 * time.Second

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

func runServer(ctx context.Context, log *slog.Logger, settings *config.Settings) error {
	log.Info("starting", "version", version)
	cfg, err := config.Load(ctx, settings.ConfigPath, os.LookupEnv)
	if err != nil {
		return err
	}
	logConfig(log, cfg)

	db, err := store.Open(ctx, settings.DataDir)
	if err != nil {
		return err
	}
	defer db.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", web.Livez)

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", settings.Listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    64 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	log.Info("listening", "addr", ln.Addr().String())

	var wg sync.WaitGroup
	watcher := config.NewWatcher(ctx, settings.ConfigPath, os.LookupEnv, clock.Real())
	wg.Go(func() {
		_ = watcher.Run(ctx, func(_ context.Context, c *config.Config) { // ends with ctx
			logConfig(log, c)
		}, func(_ context.Context, err error) {
			log.Error("config reload failed, keeping the previous config", "error", err.Error())
		})
	})

	serveErr := make(chan error, 1)
	wg.Go(func() { serveErr <- srv.Serve(ln) })

	select {
	case err := <-serveErr:
		wg.Wait()
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	log.Info("shutting down")
	// The signal context is cancelled; shutdown gets its own budget.
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), drainTimeout)
	defer cancel()
	if err := srv.Shutdown(drainCtx); err != nil {
		log.Warn("aborting running requests", "error", err.Error())
		_ = srv.Close() // the listener is already closed; remaining connections are cut
	}
	wg.Wait()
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
