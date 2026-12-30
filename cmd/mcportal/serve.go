package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/WackEarl/mcportal/examples"
	"github.com/WackEarl/mcportal/internal/approk"
	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/dockerctl"
	"github.com/WackEarl/mcportal/internal/doctor"
	"github.com/WackEarl/mcportal/internal/hub"
	"github.com/WackEarl/mcportal/internal/logging"
	"github.com/WackEarl/mcportal/internal/packages"
	"github.com/WackEarl/mcportal/internal/provision"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/unlock"
	"github.com/WackEarl/mcportal/internal/upstream"
	"github.com/WackEarl/mcportal/internal/web"
)

// drainTimeout is how long running requests get on SIGTERM before they are
// cancelled. It is a part of stopTimeout, which leaves the rest for closing the
// servers' sessions, the queued events and the store.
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

// serve runs the server. It takes no arguments: an argument is a usage
// error, so that a typo cannot start the server by accident.
func serve(ctx context.Context, args []string, stderr io.Writer, getenv func(string) string) int {
	if len(args) != 0 {
		fmt.Fprintln(stderr, `usage: mcportal serve   (see "mcportal serve --help")`)
		return 2
	}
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
	budget, release := newStopBudget(ctx, log)
	defer release()
	trusted, err := auth.ParsePrefixes(settings.TrustedProxies)
	if err != nil {
		return fmt.Errorf("MCPORTAL_TRUSTED_PROXIES: %w", err)
	}
	seedConfig(log, settings.ConfigPath, examples.DefaultMCPJSON)
	// The watcher's baseline is exactly the content loaded here, so no
	// change between loading and watching is lost.
	watcher := config.NewWatcher(settings.ConfigPath, os.LookupEnv, clock.Real(), settings.ParseOptions()...)
	cfg, err := watcher.Load(ctx)
	if err != nil {
		return err
	}
	docker := dockerProxies{wake: settings.DockerURL != "", sandbox: settings.DockerSandboxURL != ""}
	logConfig(log, cfg, docker)
	if w := config.FilePermissionWarning(settings.ConfigPath, settings.ChildUID, settings.ChildGID); w != "" {
		log.Warn(w)
	}
	if w := publicURLWarning(settings.PublicURL); w != "" {
		log.Warn(w)
	}

	db, err := store.Open(ctx, settings.DataDir, clock.Real())
	if err != nil {
		return err
	}
	defer db.Close()
	// Before the bot count below and before anything is served, so that a
	// provisioned token works from the first request.
	if err := provision.Run(ctx, log, db, provisionOptions(settings, cfg)); err != nil {
		return fmt.Errorf("provisioning: %w", err)
	}
	warnUnknownBots(ctx, log, db, cfg.Access)

	if n, err := db.CountActiveClients(ctx); err != nil {
		return err
	} else if n == 0 {
		log.Warn("no bot tokens yet: /hub refuses every request; create one with \"mcportal token create <bot>\"")
	}
	authn := auth.New(auth.Options{
		Clients: db, Logger: log, TrustedProxies: trusted,
		Rate: float64(settings.BotRate), Burst: settings.BotBurst, MaxConcurrent: settings.BotConcurrency,
	})

	transfers, err := newTransfers(log, settings, db, authn)
	if err != nil {
		return err
	}

	var secretKey *auth.SecretKey
	if settings.SecretKey != "" {
		if secretKey, err = auth.ParseSecretKey(settings.SecretKey); err != nil {
			return err
		}
	}
	logOperator(ctx, log, db, secretKey)

	approver, err := newApprover(log, settings, cfg)
	if err != nil {
		return err
	}
	// Signed events: created before the supervisor and the unlock service,
	// whose callbacks emit them; closed after both have stopped.
	pe := newPortalEvents(ctx, log, version)
	defer func() { pe.close(ctx, budget.atMost(eventsCloseTimeout)) }()
	pe.setReceivers(cfg.Events) //nolint:contextcheck // the dispatcher owns the lifetime of its deliveries; close ends them
	if len(cfg.Events) > 0 {
		log.Info("signed events enabled", "receivers", receiverNames(cfg.Events))
	}
	db.SetGrantObserver(pe.onGrant)
	if w := childSeparationWarning(settings.ChildUID == nil, os.Geteuid()); w != "" {
		log.Warn(w)
	}
	// A nil *dockerctl.Client must not become a non-nil interface.
	var containers supervisor.Containers
	if docker.wake {
		containers = dockerctl.New(settings.DockerURL, nil)
	}
	// The sandbox has its own proxy with create rights, never the wake one.
	var sandbox *dockerctl.Client
	if docker.sandbox {
		sandbox = dockerctl.New(settings.DockerSandboxURL, nil)
	}
	// Closed last: the installs of packages end with the process.
	pkgs := newPackageManager(ctx, log, settings)
	defer budget.wait("package installs", pkgs.Close)
	pw := newPinWatch(db, log, pe.d.Emit)
	sv := supervisor.New(supervisor.Options{
		Containers:      containers,
		Connector:       supervisor.Upstream(upstream.NewConnector(connectorOptions(log, settings, sandbox, pkgs))),
		Store:           db,
		Pins:            db,
		MaxBotInstances: settings.MaxBotInstances,
		OnTools:         pw.onTools,
		Logger:          log,
		DefaultIdle:     time.Duration(settings.IdleMinutes) * time.Minute,
		OnStatus:        pe.onStatus,
	})
	// A changed secret file of an instance of a server with bot variables
	// reloads like one that the config names.
	followInstanceFiles(watcher, sv)
	// The supervisor context outlives the signal context: servers are
	// stopped only after the HTTP server has drained.
	supCtx, stopSupervisor := context.WithCancel(context.WithoutCancel(ctx))
	defer stopSupervisor()
	supDone := make(chan error, 1)
	go func() { supDone <- sv.Run(supCtx, cfg) }()
	// Packages are installed ahead of the first call, so that it does not
	// wait for them.
	var installs sync.WaitGroup
	defer func() { // stop first: an install waits for its context
		stopSupervisor()
		budget.wait("background checks", installs.Wait)
	}()
	installs.Go(func() { preinstall(supCtx, log, pkgs, cfg) })

	us := unlock.New(unlock.Options{
		Store: db, Logger: log, Approver: approver, Limits: limitsOf(sv), MaxTools: maxToolsOf(sv), ToolLocked: toolLockedOf(sv),
		AuditRetentionDays: settings.AuditRetentionDays,
		OnGrantsEnded: func(ctx context.Context, server string, ended, holders []string) {
			// On-demand servers sleep when their last unlock ended.
			if err := sv.SleepAfterUnlock(ctx, server, ended, holders); err != nil {
				log.Warn("putting the server to sleep after its last unlock failed", "server", server, "error", err.Error())
			}
		},
	})
	unlockDone := make(chan error, 1)
	go func() { unlockDone <- us.Run(supCtx) }() // ends with the supervisor context
	if c, ok := approver.(*approk.Client); ok {
		installs.Go(func() { checkApprokAction(supCtx, log, c) }) // ends at the latest after its 10 s timeout
	}

	hubOpts := hub.Options{
		Logger: log, Version: version, MaxBodyBytes: int64(settings.MaxBodyMB) << 20, Unlocker: us,
		UnlockPage: unlockPage(db, settings.PublicURL), Files: transfers,
		OnFetched: auditFetched(db),
	}
	var pm *portalMetrics
	sw := newSecretWatch(log, db.Audit, pe.d.Emit)
	hubOpts.OnSecret = sw.onSecret
	if settings.MetricsEnabled() {
		pm = newPortalMetrics(version, sv)
		pe.attach(pm.reg)
		hubOpts.OnCall = pm.onCall
		sw.count = pm.onSecret
	}
	hb := hub.New(sv, hubOpts)
	hb.SetUnlockVisible(cfg.HasUnlock())
	hb.SetAccess(cfg.Access)
	// A change of the config while MCPortal was stopped is audited before the
	// first request is accepted.
	reconcileAccess(ctx, log, cfg, db)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", web.Livez)
	mux.HandleFunc("GET /healthz", web.Livez) // deprecated alias of /livez
	mux.Handle("GET /readyz", web.Readyz(func(ctx context.Context) bool { return sv.Ready() && db.Ping(ctx) == nil }))
	mux.Handle("GET /version", web.Version(version))
	mux.Handle("GET /health", healthHandler(authn, sv, version, hb.Allows))
	mux.Handle("/hub", authn.Middleware(hb.Handler()))
	if transfers != nil {
		mux.Handle("/files", transfers)
		installs.Go(func() { transfers.Run(supCtx) })
		log.Info("file links enabled", "path", "/files", "maxFileMB", settings.FileLinksMB)
	}
	var reader approvalReader
	if c, ok := approver.(*approk.Client); ok {
		reader = c
	}
	var updates *web.UpdateChecker
	if settings.UpdateCheck {
		updates = web.NewUpdateChecker(supCtx)
	}
	web.New(web.Options{
		Build: web.NewBuild(version, commit, date), Updates: updates,
		Checks: statusChecks(statusSources{
			DatabaseOK:   func(ctx context.Context) bool { return db.Ping(ctx) == nil },
			ServersReady: sv.Ready,
			Approk:       reader,
			CallbackOn:   approver != nil && settings.ApprokCallbackSecret != "",
			LastDelivery: db.LastDelivery,
			Now:          time.Now,
			Log:          log,
		}),
		Store: db, Unlock: us, LockedServers: lockedServers(sv), Servers: statusPageServers(sv), Logger: log, SecretKey: secretKey,
		ClientIP: authn.ClientIP, InsecureCookies: strings.HasPrefix(settings.PublicURL, "http://"),
	}).Register(mux)
	if pm != nil && settings.MetricsListen == "" {
		mux.Handle("/metrics", pm.reg.Handler(settings.MetricsToken))
		log.Info("metrics enabled", "path", "/metrics", "token", true)
	}
	if approver != nil && settings.ApprokCallbackSecret != "" {
		mux.Handle("/approk/callback", approk.NewCallbackHandler(approk.CallbackOptions{
			Secret: settings.ApprokCallbackSecret, Deliveries: db, Reconciler: us, Logger: log,
		}))
		log.Info("approk callbacks enabled", "path", "/approk/callback")
	}

	stopServices := func() {
		stopSupervisor()
		budget.wait("unlock service", func() { waitUnlock(log, unlockDone) })
		budget.wait("servers", func() {
			if err := <-supDone; err != nil {
				log.Warn("supervisor stopped with an error", "error", err.Error())
			}
		})
	}
	failStart := func(err error) error {
		stopServices()
		return err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", settings.Listen)
	if err != nil {
		return failStart(fmt.Errorf("listen: %w", err))
	}
	var metricsLn net.Listener
	if pm != nil && settings.MetricsListen != "" {
		if metricsLn, err = (&net.ListenConfig{}).Listen(ctx, "tcp", settings.MetricsListen); err != nil {
			_ = ln.Close()
			return failStart(fmt.Errorf("metrics listen: %w", err))
		}
	}
	// Requests get their own base context: on SIGTERM they may finish
	// within drainTimeout and are cancelled only afterwards.
	reqCtx, cancelRequests := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelRequests()
	srv := newHTTPServer(reqCtx, mux)
	log.Info("listening", "addr", ln.Addr().String())

	// The watcher, and a reload it is in, also end when the HTTP server fails.
	watchCtx, stopWatcher := context.WithCancel(ctx)
	defer stopWatcher()
	var wg sync.WaitGroup
	wg.Go(func() {
		_ = watcher.Run(watchCtx, func(ctx context.Context, c *config.Config) { // ends with watchCtx
			pe.setReceivers(c.Events) //nolint:contextcheck // as above
			logConfig(log, c, docker)
			warnUnknownBots(ctx, log, db, c.Access)
			if err := switchConfig(ctx, hb, sv, c); err != nil {
				log.Warn("config reload interrupted", "error", err.Error())
			}
			// After the switch: the audit log records what is in force. A failed
			// entry is retried at the next check.
			reconcileAccess(ctx, log, c, db)
			installs.Go(func() { preinstall(supCtx, log, pkgs, c) })
			hb.SetUnlockVisible(c.HasUnlock())
		}, func(_ context.Context, err error) {
			log.Error("config reload failed, keeping the previous config", "error", err.Error())
		})
	})

	serveErr := make(chan error, 1)
	wg.Go(func() { serveErr <- srv.Serve(ln) })

	// /metrics on its own address: nothing else is served there, and /metrics
	// is not served on the main address.
	var metricsSrv *http.Server
	if metricsLn != nil {
		mm := http.NewServeMux()
		mm.Handle("/metrics", pm.reg.Handler(settings.MetricsToken))
		metricsSrv = newHTTPServer(reqCtx, mm)
		log.Info("metrics listening", "addr", metricsLn.Addr().String(), "path", "/metrics", "token", settings.MetricsToken != "")
		if settings.MetricsToken == "" && !isLoopback(metricsLn.Addr()) {
			log.Warn("metrics are served without a token on a non-loopback address; set MCPORTAL_METRICS_TOKEN or bind to 127.0.0.1")
		}
		wg.Go(func() {
			if err := metricsSrv.Serve(metricsLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("metrics server stopped with an error", "error", err.Error())
			}
		})
	}

	select {
	case err := <-serveErr:
		// Logged before anything is waited for: the port is closed already.
		log.Error("the HTTP server failed, shutting down", "error", err.Error())
		stopWatcher()
		if metricsSrv != nil {
			_ = metricsSrv.Close()
		}
		stopServices()
		budget.wait("config watcher", wg.Wait)
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	log.Info("shutting down")
	var drain sync.WaitGroup
	if metricsSrv != nil {
		// Its requests are tiny; never cancel the others.
		drain.Go(func() { shutdownServer(ctx, log, metricsSrv, func() {}, time.Second) })
	}
	shutdownServer(ctx, log, srv, cancelRequests, budget.atMost(drainTimeout))
	drain.Wait()
	// The servers first: whatever else hangs, their processes are stopped.
	stopServices()
	budget.wait("config watcher", wg.Wait)
	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	log.Info("stopped")
	return nil
}

// switchConfig puts the access lists and the servers of c in force together: a
// call is decided on the previous config or on c, never on the lists of one and
// the server settings of the other. Until every server has its new settings a bot
// may use what both configs allow, so what c takes away is gone at once. A
// removed server that ends slowly delays neither; switchConfig returns when it
// has ended. On an error (only on shutdown) the lists stay narrowed.
func switchConfig(ctx context.Context, hb *hub.Hub, sv *supervisor.Supervisor, c *config.Config) error {
	hb.NarrowAccess(c.Access)
	_, err := sv.ReloadWith(ctx, c, func() { hb.SetAccess(c.Access) })
	return err
}

// followInstanceFiles makes the watcher reload when a secret file of an
// instance of a server with bot variables changed: their paths are not in the
// config, they are known only after a bot used the server.
func followInstanceFiles(w *config.Watcher, sv *supervisor.Supervisor) {
	w.SetExtraFiles(sv.InstanceFiles)
}

// isLoopback reports whether addr is a loopback address.
func isLoopback(addr net.Addr) bool {
	ap, err := netip.ParseAddrPort(addr.String())
	return err == nil && ap.Addr().IsLoopback()
}

// waitUnlock waits for the unlock service, which ends with the supervisor
// context.
func waitUnlock(log *slog.Logger, done <-chan error) {
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		log.Warn("unlock service stopped with an error", "error", err.Error())
	}
}

// healthHandler answers /health: "ok" without a token; with a valid bot
// token the servers the bot may use (its access list) with their status and
// config errors, and the version. Invalid tokens count as failed attempts like on /hub.
func healthHandler(authn *auth.Authenticator, sv *supervisor.Supervisor, version string, allows func(bot, server string) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			web.Livez(w, r)
			return
		}
		bot, err := authn.Authenticate(r.Context(), r)
		if err != nil {
			authn.WriteError(w, err)
			return
		}
		type server struct {
			Name   string `json:"name"`
			Status string `json:"status"`
			Error  string `json:"error,omitempty"`
			// MemoryBytes is the resident memory of a running stdio server.
			MemoryBytes *int64 `json:"memoryBytes,omitempty"`
			// CPUPercent is the CPU use of a running stdio server since the
			// previous status request, in percent of one core.
			CPUPercent *float64 `json:"cpuPercent,omitempty"`
		}
		servers := []server{}
		for _, info := range sv.List() {
			if !allows(bot, info.Name) {
				continue
			}
			servers = append(servers, server{Name: info.Name, Status: string(info.Status), Error: info.Config.Error, MemoryBytes: info.MemoryBytes, CPUPercent: info.CPUPercent})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "version": version, "servers": servers})
	})
}

// logOperator says at start whether the password page is on.
func logOperator(ctx context.Context, log *slog.Logger, db *store.Store, key *auth.SecretKey) {
	op, err := db.GetOperator(ctx)
	switch {
	case errors.Is(err, store.ErrNotFound):
		log.Info("password page off: no operator password; set one with \"mcportal passwd\"")
	case err != nil:
		log.Error("reading the operator failed", "error", err.Error())
	case op.TOTPSecret != "" && key == nil:
		log.Error("TOTP is enabled but MCPORTAL_SECRET_KEY is not set: logins to the password page fail")
	default:
		log.Info("password page on", "path", "/unlock", "totp", op.TOTPSecret != "")
	}
}

// unlockPage returns the links to requests on the password page for the
// bots: only with MCPORTAL_PUBLIC_URL and while a password is set. The link
// has no user info: a password in the address (a reverse proxy's basic auth)
// does not go to the bots.
func unlockPage(db *store.Store, publicURL string) func(context.Context, string) string {
	publicURL = doctor.StripUserInfo(publicURL)
	return func(ctx context.Context, id string) string {
		if publicURL == "" {
			return ""
		}
		if _, err := db.GetOperator(ctx); err != nil {
			return ""
		}
		return publicURL + "/unlock/r/" + id
	}
}

// lockedServers lists the servers with unlock settings.
//
// It reads the configuration only (OwnConfig), not the status: the unlock page
// asks it at every view, and a status request scans /proc and takes a CPU
// sample of every running server.
func lockedServers(sv configSource) func() []string {
	return func() []string {
		var out []string
		for _, name := range sv.Names() {
			if cfg, err := sv.OwnConfig(name); err == nil && cfg.Error == "" && cfg.Unlock != nil {
				out = append(out, name)
			}
		}
		return out
	}
}

// limitsOf returns the current unlock settings of a server from the
// supervisor, so that reloads take effect at once.
func limitsOf(sv lookupSource) unlock.Limits {
	return func(server string) (int, bool) {
		cfg, err := sv.OwnConfig(server)
		if err != nil || cfg.Error != "" || cfg.Unlock == nil {
			return 0, false
		}
		return cfg.Unlock.MaxMinutes, true
	}
}

// maxToolsOf returns how many tools one unlock request for a server can name
// now; 0 for a server without unlock settings.
func maxToolsOf(sv lookupSource) func(server string) int {
	return func(server string) int {
		cfg, err := sv.OwnConfig(server)
		if err != nil || cfg.Error != "" || cfg.Unlock == nil {
			return 0
		}
		return cfg.Unlock.ToolLimit()
	}
}

// lookupSource is what the questions about the configuration need from the
// supervisor: OwnConfig and OwnInfo, which are no status requests (no /proc
// scan, no CPU sample), and not Info. Both see a server with bot variables as
// it is configured, not as its shell.
type lookupSource interface {
	OwnConfig(name string) (*config.Server, error)
	OwnInfo(name string) (supervisor.Info, error)
}

// configSource adds the names of the servers, also without a status request.
type configSource interface {
	lookupSource
	Names() []string
}

// toolLockedOf says from the supervisor's current config and tool list
// whether a tool of a server can be locked: it is locked for every call, or an
// unlock rule locks some calls of it (request_unlock and the unlock in advance
// ask this, so it must agree with the gate).
func toolLockedOf(sv lookupSource) func(server, tool string) bool {
	return func(server, tool string) bool {
		info, err := sv.OwnInfo(server)
		return err == nil && info.Config.Error == "" && info.Lockable(tool)
	}
}

// newApprover returns the approk client, or nil if approk is not
// configured.
func newApprover(log *slog.Logger, settings *config.Settings, cfg *config.Config) (unlock.Approver, error) {
	if settings.ApprokURL == "" {
		log.Info("approk binding off: unlock requests are decided with the CLI")
		return nil, nil
	}
	client, err := approk.New(approk.Options{BaseURL: settings.ApprokURL, Token: settings.ApprokToken, Action: settings.ApprokAction, Logger: log})
	if err != nil {
		return nil, fmt.Errorf("approk: %w", err)
	}
	log.Info("approk binding on", "action", client.Action(), "callbacks", settings.ApprokCallbackSecret != "")
	for _, name := range cfg.Names() {
		if s := cfg.Servers[name]; s.Unlock != nil && !approk.ValidServerName(name) {
			log.Warn("locked server name is not accepted by approk's unlock action; unlock it with the CLI", "server", name)
		}
	}
	return client, nil
}

// dockerProxies tells which Docker socket proxies are configured.
// warnUnknownBots logs the bots of the access lists that have no active
// token: usually a typo in the bot name, which would leave the real bot
// without its list.
func warnUnknownBots(ctx context.Context, log *slog.Logger, db *store.Store, access *config.Access) {
	bots := access.Bots()
	if len(bots) == 0 {
		return
	}
	clients, err := db.ListClients(ctx)
	if err != nil {
		log.Warn("checking the bots of the access lists failed", "error", err.Error())
		return
	}
	active := map[string]bool{}
	for _, c := range clients {
		active[c.Name] = !c.Disabled
	}
	for _, bot := range bots {
		if !active[bot] {
			log.Warn("an access list names a bot without an active token", "bot", bot)
		}
	}
}

type dockerProxies struct{ wake, sandbox bool }

// logConfig logs the servers that need attention. docker tells which Docker
// socket proxies are configured.
func logConfig(log *slog.Logger, cfg *config.Config, docker dockerProxies) {
	for _, name := range cfg.Names() {
		s := cfg.Servers[name]
		switch {
		case s.Error != "":
			log.Error("server not served", "server", name, "status", "config_error", "error", s.Error)
		case s.Wake != nil && !docker.wake:
			log.Error("server has \"wake\" but MCPORTAL_DOCKER_URL is not set; calls to it fail with config_error", "server", name)
		case s.Kind == config.KindDocker && !docker.sandbox:
			log.Error("docker server but MCPORTAL_DOCKER_SANDBOX_URL is not set; calls to it fail with config_error", "server", name)
		case s.Kind == config.KindDocker:
			log.Info("docker sandbox server", "server", name, "network", s.Sandbox.Network, "memoryBytes", s.Sandbox.MemoryBytes)
		case s.Unlock != nil:
			log.Info("locked server", "server", name, "tools", s.Unlock.Tools, "rules", len(s.Unlock.Rules), "lockUnlessReadOnly", s.Unlock.LockUnlessReadOnly, "maxMinutes", s.Unlock.MaxMinutes, "maxTools", s.Unlock.ToolLimit())
		}
		if s.Error == "" && s.PinTools {
			log.Info("tool pinning on: only approved tools are served; approve them with \"mcportal pin\"", "server", name)
		}
		if a, r := s.ScanModes(); s.Error == "" && (a != config.ScanOff || r != config.ScanOff) {
			log.Info("secret detection on", "server", name, "arguments", a.String(), "results", r.String())
		}
		if s.Error == "" && len(s.RateLimits) > 0 {
			log.Info("call limits", "server", name, "tools", slices.Sorted(maps.Keys(s.RateLimits)))
		}
	}
	for _, w := range cfg.Warnings {
		log.Warn("config warning", "warning", w)
	}
}

// childSeparationWarning is the warning logged at startup when stdio servers
// are not separated from MCPortal by their own UID, or "" when they are.
// Without MCPORTAL_CHILD_UID they run as MCPortal's own user and can read and
// change its data and grants, whether MCPortal runs as root or not.
func childSeparationWarning(noChildUID bool, euid int) string {
	if !noChildUID {
		return ""
	}
	if euid == 0 {
		return "MCPORTAL_CHILD_UID/GID are not set: stdio servers run as root with access to MCPortal's data and grants"
	}
	return fmt.Sprintf("MCPORTAL_CHILD_UID/GID are not set: stdio servers run as MCPortal's own UID %d and can read and change its data and grants", euid)
}

// provisionOptions returns what to provision at start: the operator password
// file of the settings and the bots of the config.
// A nil cfg (a config that cannot be loaded) provisions no bots.
func provisionOptions(settings *config.Settings, cfg *config.Config) provision.Options {
	opts := provision.Options{
		OperatorFile: settings.OperatorFile,
		ChildUID:     settings.ChildUID,
		ChildGID:     settings.ChildGID,
	}
	if cfg != nil {
		opts.Bots = cfg.Provision
	}
	return opts
}

// serverStatuses lists the configured servers for the status page.
func statusPageServers(sv *supervisor.Supervisor) func() []web.ServerStatus {
	return func() []web.ServerStatus {
		infos := sv.List()
		out := make([]web.ServerStatus, 0, len(infos))
		for _, info := range infos {
			st := web.ServerStatus{
				Name: info.Name, Kind: string(info.Config.Kind), Status: string(info.Status),
				Since: info.Since, MemoryBytes: info.MemoryBytes, CPUPercent: info.CPUPercent,
				Tools: len(info.Tools), ToolsKnown: info.ToolsKnown, Error: info.LastError,
			}
			if info.Config.Error != "" {
				st.Error = info.Config.Error
			}
			out = append(out, st)
		}
		return out
	}
}

// seedConfig writes the example configuration when there is no config file
// yet or it is empty, so that a first start with an empty /config does not
// stop with an error. A file with content is never touched. A failure is only
// a warning: loading the file right after reports the real problem.
func seedConfig(log *slog.Logger, path string, content []byte) {
	mode, err := config.EnsureDefault(path, content)
	switch {
	case err != nil:
		log.Warn("could not create the default config file; create it yourself, or mount a writable directory at its place (see docs/deployment.md)", "path", path, "error", err.Error())
	case mode != config.SeedNone:
		perm := "unknown"
		if fi, err := os.Stat(path); err == nil {
			perm = fmt.Sprintf("%04o", fi.Mode().Perm())
		}
		log.Info("no config yet: wrote the example servers as the default config; edit it to your needs, it reloads when it changes", "path", path, "action", string(mode), "mode", perm, "bytes", len(content))
	}
}

// connectorOptions are the settings of the connections to the servers.
func connectorOptions(log *slog.Logger, settings *config.Settings, sandbox *dockerctl.Client, pkgs *packages.Manager) upstream.Options {
	return upstream.Options{
		Logger: log, Version: version, ChildUID: settings.ChildUID, ChildGID: settings.ChildGID,
		Sandbox: sandbox, Packages: pkgs,
		MaxResultBytes: maxResultBytes(settings.MaxBodyMB, settings.FileLinksMB),
	}
}

// maxResultBytes is the largest answer read from a stdio or docker server:
// MCPORTAL_MAX_BODY_MB, but at least the default, so that a small request limit
// does not refuse answers, and at most 256 MiB, because an answer is held in
// memory. With file links (fileMB is not 0) the largest file must fit in, also
// from a server that sends its base64 twice (content and structuredContent).
func maxResultBytes(bodyMB, fileMB int) int64 {
	limit := min(max(int64(bodyMB)<<20, upstream.DefaultMaxResultBytes), 256<<20)
	if fileMB > 0 {
		limit = max(limit, int64(fileMB)<<20*8/3+1<<20)
	}
	return limit
}
