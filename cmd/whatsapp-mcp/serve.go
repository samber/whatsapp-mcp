package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/samber/whatsapp-mcp/internal/brand"
	"github.com/samber/whatsapp-mcp/internal/config"
	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/jobs"
	"github.com/samber/whatsapp-mcp/internal/limits"
	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/obs"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/tools"
	"github.com/samber/whatsapp-mcp/internal/wa"
	"github.com/samber/whatsapp-mcp/internal/waauth"
	"github.com/samber/whatsapp-mcp/internal/web"
)

const (
	// pairingCallbackPath is the path the authorization server serves as its
	// upstream callback, where the pairing flow hands the browser back.
	pairingCallbackPath = "/oauth/whatsapp/callback"
	// authScope is the only scope the authorization server grants.
	authScope = "whatsapp"
	// authScopeSentence completes the consent page's "It will be able to ...".
	// The page comes before pairing and reads the same for every account:
	// the user chooses read only or read and write after linking, and sending
	// is not offered to every account.
	authScopeSentence = "read messages in your WhatsApp account through a linked device, and send messages only if you allow it after linking and this server offers it for your account"
	// authNextStep tells the user, under the consent buttons, what follows Allow.
	authNextStep = "Next, you link WhatsApp to this server as a linked device."
	// refreshTokenTTL is how long an unused refresh token lives (spec §6.4);
	// the 180-day inactivity purge of internal/jobs matches it.
	refreshTokenTTL = 180 * 24 * time.Hour
	// authSecretLabel is the HKDF label deriving the authorization server's
	// secrets (token signatures) from the encryption keys.
	authSecretLabel = "mcpauth-secret" //nolint:gosec // G101: an HKDF label, not a credential
	// readHeaderTimeout bounds slow-header (Slowloris) clients.
	readHeaderTimeout = 10 * time.Second
	// readTimeout bounds reading a whole request, body included, so a client
	// trickling a body cannot hold a connection; every request body here
	// (MCP JSON-RPC, OAuth forms) is a few KiB and arrives in well under a second.
	readTimeout = 30 * time.Second
	// msgDebugPersonalData warns at startup with the debug level: the tools
	// never log arguments or results, but whatsmeow's debug lines are passed
	// through as written and name accounts.
	msgDebugPersonalData = "debug log level writes personal data to logs: tool arguments and results are never logged, but whatsmeow's own debug lines are passed through verbatim and include JIDs and phone numbers"
	// idleTimeout closes idle keep-alive connections that PaaS routers leave open.
	idleTimeout = 120 * time.Second
)

// newLogger returns the JSON logger of serve and makes it the default. Every
// line that names a user by id also carries a human-readable label once the
// store is open: the caller gives the returned labeler its lookup then.
func newLogger(stdout io.Writer, level slog.Level) (*slog.Logger, *obs.UserLabeler) {
	labeler := obs.NewUserLabeler()

	log := slog.New(labeler.Wrap(slog.NewJSONHandler(stdout, &slog.HandlerOptions{Level: level})))
	slog.SetDefault(log)

	return log, labeler
}

// goAll starts each run in its own goroutine of bg, all on ctx.
func goAll(ctx context.Context, bg *sync.WaitGroup, runs ...func(context.Context)) {
	for _, run := range runs {
		bg.Go(func() { run(ctx) })
	}
}

// runServe runs the HTTP server until ctx is done, then stops within
// shutdownTimeout: the background jobs stop taking new work, requests
// drain (serveUntilDone), the jobs end, pending chat anchors are written, the
// WhatsApp sessions disconnect and the store closes last. Logs go to stdout as JSON.
func runServe(ctx context.Context, cfg config.Config, stdout io.Writer) (err error) {
	log, labeler := newLogger(stdout, cfg.LogLevel)

	if cfg.LogLevel <= slog.LevelDebug {
		log.WarnContext(ctx, msgDebugPersonalData)
	}

	if cfg.IgnoredAllowlist > 0 {
		log.WarnContext(ctx, "read-only allowlist ignored because read-only mode is off", slog.Int("entries", cfg.IgnoredAllowlist))
	}

	kr, err := crypto.ParseKeyring(cfg.EncryptionKeys)
	if err != nil {
		return err
	}

	// Held until every other deferred step ran, so rekey cannot start while
	// this process still has the database open.
	release, err := lockDatabase(cfg.DBPath)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()

	st, err := store.OpenWithLogger(ctx, cfg.DBPath, kr, log)
	if err != nil {
		return err
	}
	// Deferred first, so it runs last, after the servers, jobs and sessions
	// stopped. A normal stop closes it itself, in order (stopServe), and the
	// defer then does nothing.
	closeStore := sync.OnceValue(st.Close)
	stopped := false

	labeler.SetLookup(st.UserLabel)

	defer func() {
		if !stopped {
			err = errors.Join(err, closeStore())
		}
	}()

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	metrics := obs.NewMetrics(reg)
	obs.RegisterConfig(reg, configSettings(cfg))
	metrics.SetMaxInFlight(cfg.MaxInFlightRequests)

	var metricsHandler http.Handler
	if cfg.Metrics {
		metricsHandler = promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
	}

	authStore := st.AuthStore(time.Now)

	// draining closes when the stop starts: long-lived MCP streams end then
	// while tool calls run on.
	draining, endStreams := newDraining()
	defer endStreams()

	side, err := newSessions(cfg, st, kr, draining, log, metrics)
	if err != nil {
		return err
	}

	sessions, buf, pairing := side.sessions, side.buf, side.pairing

	refreshAnchorsStored(ctx, metrics, st, log)
	obs.RegisterMsgbuf(reg, buf)
	metrics.WatchRuntime(runtimeSources(side))

	a, err := newApp(appDeps{
		cfg:            cfg,
		auth:           authConfig(cfg, kr, log, metrics),
		st:             st,
		authStore:      authStore,
		sessions:       sessions,
		accounts:       sessions,
		watches:        sessions,
		upstream:       pairing,
		log:            log,
		metrics:        metrics,
		metricsHandler: metricsHandler,
		draining:       draining,
	})
	if err != nil {
		return err
	}

	// Request contexts outlive ctx: the stop lets requests in flight finish,
	// and cancels the ones still running at the drain deadline, which then
	// return before the store closes.
	reqCtx, stopRequests := context.WithCancel(context.WithoutCancel(ctx))
	defer stopRequests()

	handlers := newInFlight()

	servers := []*http.Server{newHTTPServer(reqCtx, cfg.Listen, handlers.track(a.handler), log)}
	if cfg.Metrics && cfg.MetricsListen != "" {
		servers = append(servers, newHTTPServer(reqCtx, cfg.MetricsListen, handlers.track(web.NewMetricsHandler(cfg, metricsHandler)), log))
	}

	listeners, err := listenAll(ctx, servers)
	if err != nil {
		return err
	}

	// The jobs stop taking new work at the signal; after a serve failure,
	// once the drain is over.
	bgCtx, stopBackground := context.WithCancel(ctx)
	defer stopBackground()

	var bg sync.WaitGroup
	// The scheduler finishes a message it is sending before the sessions close.
	// At the stop, pairings in progress close: a device paired but never
	// claimed is logged out, before the sessions and the store close.
	goAll(bgCtx, &bg, a.limiter.Run, a.scheduler.Run, buf.Run, sessions.Run, pairing.Run)
	bg.Go(func() { jobs.Run(bgCtx, st, authStore, sessions, time.Now, jobs.WithObserver(metrics)) })

	stopped = true

	return stopServe(ctx, log, stopParts{
		servers: servers, listeners: listeners,
		plan: shutdownPlan{
			timeout: shutdownTimeout, reserve: shutdownReserve,
			endStreams: endStreams, stopRequests: stopRequests, handlers: handlers,
			flushReserve: anchorFlushReserve,
		},
		stopBackground: stopBackground,
		background:     &bg,
		sessions:       sessions,
		closeStore:     closeStore,
	})
}

// authConfig is the authorization server's configuration for cfg: whatsapp-mcp's
// scope, consent lines, refresh lifetime and branding, and its pairing callback.
func authConfig(cfg config.Config, kr *crypto.Keyring, log *slog.Logger, metrics *obs.Metrics) mcpauth.Config {
	siteURL := ""
	if cfg.SiteURL != nil {
		siteURL = cfg.SiteURL.String()
	}

	// The active key signs; the older keys, in keyring order, still verify the
	// tokens they signed, so a key rotation signs nobody out while the old
	// key stays listed (docs/self-hosting.md).
	secret, rotated := kr.HMACSecrets(authSecretLabel)

	return mcpauth.Config{
		Issuer:         issuerOf(cfg),
		Scope:          authScope,
		ScopeSentence:  authScopeSentence,
		NextStep:       authNextStep,
		RefreshTTL:     refreshTokenTTL,
		EnableDCR:      cfg.EnableDCR,
		CallbackPath:   pairingCallbackPath,
		Branding:       brand.Branding(siteURL),
		PageTemplates:  waauth.PageTemplates(),
		Secret:         secret,
		RotatedSecrets: rotated,
		Logger:         log,
		Metrics:        metrics.Auth(),
	}
}

// issuerOf is the authorization server's issuer: the base URL without its
// trailing slash.
func issuerOf(cfg config.Config) string {
	return strings.TrimSuffix(cfg.BaseURL.String(), "/")
}

// pagesUser is an upstream that renders its own pages and resumes sign-ins
// through the authorization server (*waauth.Upstream).
type pagesUser interface {
	UsePages(p waauth.Pages)
}

// mounts registers several route sets on one mux.
type mounts []web.AuthServer

// Mount implements web.AuthServer.
func (ms mounts) Mount(mux *http.ServeMux) {
	for _, m := range ms {
		m.Mount(mux)
	}
}

// runtimeSources are the live figures the metrics read at scrape time.
func runtimeSources(side whatsappSide) obs.Sources {
	return obs.Sources{
		LiveSessions:   side.sessions.LiveSessions,
		Pairings:       side.pairing.InProgress,
		AnchorsDropped: side.sessions.AnchorsDropped,
		Subscriptions:  side.sessions.ActiveWatches,
	}
}

// appDeps is what newApp wires together. auth is complete (issuer, callback,
// secret...); sessions serves the tool calls and upstream signs users in.
type appDeps struct {
	cfg       config.Config
	auth      mcpauth.Config
	st        *store.Store
	authStore *mcpauth.Store
	sessions  wa.Provider
	// accounts serves connection_status and unlink; the session manager in
	// production, which also unlinks a user whose last MCP client ended
	// (clientUnlinker).
	accounts tools.Accounts
	// watches opens the MCP subscriptions; the session manager in production.
	// Nil (nullable) serves none.
	watches  tools.Watcher
	upstream mcpauth.Upstream
	log      *slog.Logger
	metrics  *obs.Metrics
	// metricsHandler serves Prometheus on the main listener; nil (nullable)
	// when metrics are off.
	metricsHandler http.Handler
	// draining closes when the stop starts: it ends the MCP endpoint's
	// long-lived streams; nil (nullable) never does.
	draining <-chan struct{}
}

// app is the main listener's handler and the parts runServe drives beside it.
type app struct {
	handler http.Handler
	limiter *limits.Limiter
	// scheduler sends the scheduled messages at their time; it runs in the
	// background beside the listeners.
	scheduler *tools.Scheduler
}

// newApp builds the HTTP surface: the authorization server with its upstream
// sign-in, and the MCP endpoint behind its bearer check.
func newApp(d appDeps) (*app, error) {
	// An MCP client that loses its last token (revoked, reused, expired)
	// leaves the phone linked while another client holds it, and unlinks it
	// when it was the last. A hook the caller set stays.
	d.auth.OnGrantEnded = clientEndHook(d)

	authSrv, err := mcpauth.New(d.auth, d.authStore, d.upstream)
	if err != nil {
		return nil, err
	}

	// The pairing upstream renders its pages and resumes sign-ins through the
	// authorization server, and serves its own routes beside it.
	routes := mounts{authSrv}

	if pu, ok := d.upstream.(pagesUser); ok {
		pu.UsePages(authSrv)
	}

	if m, ok := d.upstream.(web.AuthServer); ok {
		routes = append(routes, m)
	}

	deps, err := sendSettings(d.cfg)
	if err != nil {
		return nil, err
	}

	lim := limits.New(d.cfg.RateLimitReads, d.cfg.RateLimitWrites, limits.WithGlobal(d.cfg.RateLimitGlobal))
	deps.Sessions, deps.Accounts, deps.Store, deps.Limiter = d.sessions, d.accounts, d.st, lim
	deps.Watches = d.watches
	deps.MaxInFlightRequests = d.cfg.MaxInFlightRequests
	deps.MaxInFlightStreams, deps.MaxStreamLifetime = d.cfg.MaxInFlightStreams, d.cfg.MaxStreamLifetime
	deps.Verifier, deps.ResourceMetadataURL = authSrv.Verifier(), authSrv.ResourceMetadataURL()
	deps.Version, deps.Logger, deps.Metrics, deps.Draining = appVersion(), d.log, d.metrics, d.draining
	deps.AccountJIDs = accountJIDs(d.st)
	deps.Scopes = scopeReader(d.st)
	deps.Schedule = scheduleStore(d.st)
	mcpHandler, scheduler := tools.NewHandlerWithScheduler(deps)

	return &app{
		handler:   web.WithHealth(d.cfg, healthCheck(d.st), d.metrics.HealthCheck, web.New(d.cfg, routes, mcpHandler, d.metricsHandler)),
		limiter:   lim,
		scheduler: scheduler,
	}, nil
}

// sendSettings is the sending part of the MCP endpoint's deps: read-only
// mode, its allowlist (validated again by tools.NewAllowlist) and the global
// send quotas.
func sendSettings(cfg config.Config) (tools.Deps, error) {
	allowlist, err := tools.NewAllowlist(cfg.ReadOnlyAllowlist)
	if err != nil {
		return tools.Deps{}, err
	}

	return tools.Deps{
		ReadOnly:           cfg.ReadOnly,
		ReadOnlyAllowlist:  allowlist,
		GlobalSendsPerHour: cfg.GlobalSendPerHour,
		GlobalSendsPerDay:  cfg.GlobalSendPerDay,
	}, nil
}

// accountJIDs is st as the endpoint's account lookup, nil (nullable) when no
// store is wired: a nil *store.Store inside the interface would panic.
func accountJIDs(st *store.Store) tools.AccountJIDs {
	if st == nil {
		return nil
	}

	return st
}

// scopeReader is st as the endpoint's scope lookup, nil (nullable) when no
// store is wired, for the same reason as accountJIDs.
func scopeReader(st *store.Store) tools.ScopeReader {
	if st == nil {
		return nil
	}

	return st
}

// scheduleStore is st as the endpoint's scheduled-message store, nil (nullable)
// when no store is wired, for the same reason as accountJIDs.
func scheduleStore(st *store.Store) tools.ScheduleStore {
	if st == nil {
		return nil
	}

	return st
}

// listenAll binds every server's address before anything starts serving, so a
// taken port fails the command at once. On failure it closes the listeners
// already bound.
func listenAll(ctx context.Context, servers []*http.Server) ([]net.Listener, error) {
	listeners := make([]net.Listener, 0, len(servers))

	for _, srv := range servers {
		ln, err := new(net.ListenConfig).Listen(ctx, "tcp", srv.Addr)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("listen %s: %w", srv.Addr, err), closeAll(listeners))
		}

		listeners = append(listeners, ln)
	}

	return listeners, nil
}

// newHTTPServer returns a server whose request contexts derive from base.
func newHTTPServer(base context.Context, addr string, h http.Handler, log *slog.Logger) *http.Server {
	return &http.Server{
		Addr: addr,
		// LogFailures is outermost: it also sees the answers of the in-flight cap.
		Handler:           web.LogFailures(log, h),
		BaseContext:       func(net.Listener) context.Context { return base },
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
}

func closeAll(listeners []net.Listener) error {
	var errs []error
	for _, ln := range listeners {
		errs = append(errs, ln.Close())
	}

	return errors.Join(errs...)
}
