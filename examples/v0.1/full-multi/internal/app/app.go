// Package app is the composition root of acme-api. It is the only package
// that reads configuration, and it builds, wires, runs and shuts down every
// component in a defined order.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/riverqueue/river"

	lifecycle "gorbital.dev/app"
	"gorbital.dev/buildinfo"
	"gorbital.dev/config"
	"gorbital.dev/health"
	"gorbital.dev/httpx"
	"gorbital.dev/mail"
	"gorbital.dev/modules/auditpg"
	authlib "gorbital.dev/modules/auth"
	"gorbital.dev/modules/devconsole"
	"gorbital.dev/modules/flags"
	"gorbital.dev/modules/jobs"
	"gorbital.dev/modules/mail/suppressionpg"
	"gorbital.dev/modules/observability"
	"gorbital.dev/modules/openapi"
	orgslib "gorbital.dev/modules/orgs"
	"gorbital.dev/modules/postgres"
	"gorbital.dev/modules/releases"
	"gorbital.dev/modules/settings"
	"gorbital.dev/modules/storage"
	"gorbital.dev/modules/storage/logarchive"
	"gorbital.dev/modules/telemetry"
	"gorbital.dev/ratelimit"

	"example.com/acme-api/internal/jobs/authcleanup"
	"example.com/acme-api/internal/jobs/idempotencycleanup"
	"example.com/acme-api/internal/jobs/observabilitycleanup"
	"example.com/acme-api/internal/jobs/orgspurge"
	"example.com/acme-api/internal/jobs/retention"
	authmodule "example.com/acme-api/internal/modules/auth"
	authdomain "example.com/acme-api/internal/modules/auth/domain"
	authusecase "example.com/acme-api/internal/modules/auth/usecase"
	maileventsusecase "example.com/acme-api/internal/modules/mailevents/usecase"
	opsusecase "example.com/acme-api/internal/modules/ops/usecase"
	orgsmodule "example.com/acme-api/internal/modules/orgs"
	orgsusecase "example.com/acme-api/internal/modules/orgs/usecase"
)

// ServiceName identifies the service in logs, traces and docs.
const ServiceName = "acme-api"

// App is the wired application.
type App struct {
	cfg         Config
	logger      *slog.Logger
	tel         *telemetry.Telemetry
	health      *health.Checker
	cleanup     *lifecycle.Cleanup
	metrics     *httpx.Server // nil unless METRICS_ADDR is set
	settings    *settings.Store
	flags       *flags.Store
	jobs        *jobs.Client
	jobsManager *jobs.Manager
	mailer      mail.Sender         // sends email; set once jobs exist (jobs.go)
	storage     storage.Store       // file storage (storage.go)
	storageURLs http.Handler        // serves local signed URLs; nil for other drivers
	logArchive  *logarchive.Archive // the hourly log archive (logarchive.go)
	auth        *authmodule.Module
	orgs        *orgsmodule.Module
	releases    *releases.Tracker
	collector   *observability.Collector
	streams     *observability.Streams
	devLogs     *devconsole.Logs    // nil unless the dev console is on (devconsole.go)
	console     *devconsole.Console // nil unless the dev console is on
	api         huma.API
	handler     http.Handler
	started     time.Time
	appSettings appSettings
}

// New builds the application. Components are constructed in dependency
// order; each registers its resources on the cleanup stack. Run migrations
// first (cmd/migrate).
func New(ctx context.Context, cfg Config) (*App, error) {
	if cfg.DatabaseURL.IsZero() {
		return nil, errors.New("DATABASE_URL is required")
	}
	a, err := newBase(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := a.build(ctx); err != nil {
		return nil, errors.Join(err, a.cleanup.Close(ctx))
	}
	return a, nil
}

// newBase sets up telemetry and health, which need no infrastructure.
func newBase(ctx context.Context, cfg Config) (*App, error) {
	cleanup := &lifecycle.Cleanup{}

	// Recent log records for the dev console, when it is on (devconsole.go).
	devLogs, err := newDevConsoleLogs(cfg)
	if err != nil {
		return nil, err
	}

	// The hourly log archive, collecting once build binds it to the store
	// and the logs.archive.enabled setting (logarchive.go).
	logArchive, err := newLogArchive(cfg)
	if err != nil {
		return nil, err
	}

	format := telemetry.LogFormat(cfg.LogFormat)
	if format == "" {
		format = telemetry.LogFormatText
		if cfg.Production() {
			format = telemetry.LogFormatJSON
		}
	}
	tel, err := telemetry.Setup(ctx, ServiceName, buildinfo.Read().Version,
		telemetry.WithOTLPExport(cfg.OTLPEndpoint != ""),
		telemetry.WithLogFormat(format),
		telemetry.WithLogLevel(cfg.LogLevel),
		telemetry.WithTraceContextFrom(cfg.TrustedCallers), // other clients start a new trace
		telemetry.WithPrometheus(cfg.MetricsAddr != ""),    // served by the metrics listener (metrics.go)
		telemetry.WithRuntimeMetrics(),
		telemetry.WithLogTee(devLogs.Handler()), // nil when the dev console is off
		telemetry.WithLogTee(logArchive.Handler()),
	)
	if err != nil {
		return nil, err
	}
	cleanup.Add("telemetry", tel.Shutdown)       // registered first, closed last
	cleanup.Add("log archive", logArchive.Close) // stores the partial hour while the logger still works

	return &App{
		cfg:        cfg,
		logger:     tel.Logger(),
		tel:        tel,
		health:     health.New(tel.Logger()),
		cleanup:    cleanup,
		metrics:    newMetricsServer(cfg, tel),
		devLogs:    devLogs,
		logArchive: logArchive,
		started:    time.Now(),
	}, nil
}

// build connects infrastructure, then the modules that depend on it.
func (a *App) build(ctx context.Context) error {
	pool, err := postgres.Open(ctx, a.cfg.DatabaseURL,
		postgres.WithMaxConns(a.cfg.DBMaxConns),
		postgres.WithApplicationName(ServiceName),
		postgres.WithTracerProvider(a.tel.TracerProvider()),
		postgres.WithMeterProvider(a.tel.MeterProvider()),
		postgres.WithLogger(a.logger), // records row-level security bypasses (ADR-0061)
	)
	if err != nil {
		return err
	}
	a.cleanup.Add("postgres", func(context.Context) error { pool.Close(); return nil })
	a.health.Add(postgres.HealthCheck(pool))
	warnRowLevelSecurity(ctx, a.logger, pool) // rls.go

	// Audit events from every module go to the audit_events table, listed by
	// /ops/audit (ADR-0036).
	recorder, err := auditpg.NewStore(pool)
	if err != nil {
		return err
	}

	reg := settings.NewRegistry()
	appSettings := declareSettings(reg)
	a.appSettings = appSettings
	a.settings, err = settings.NewStore(ctx, pool, reg, recorder, settings.WithLogger(a.logger))
	if err != nil {
		return err
	}

	// Feature flags (flags.go), changed through /ops/flags (ADR-0057).
	flagReg := flags.NewRegistry()
	appFlags := declareFlags(flagReg)
	a.flags, err = flags.NewStore(ctx, pool, flagReg, recorder, flags.WithLogger(a.logger))
	if err != nil {
		return err
	}

	// The mail worker delivers queued email through Mailpit in development,
	// or the provider in infra_mail.go, skipping addresses on the suppression
	// list: permanent bounces and complaints (ADR-0062).
	sender, err := newMailSender(a.cfg)
	if err != nil {
		return err
	}
	suppressions, err := suppressionpg.NewStore(pool)
	if err != nil {
		return err
	}
	workers := river.NewWorkers()
	if err := jobs.AddMailWorker(workers, mail.WithSuppressionList(sender, suppressions)); err != nil {
		return err
	}

	// Rate limits every instance shares (rate_limits.go, ADR-0052).
	limits, err := newRateLimits(pool, appSettings, a.logger)
	if err != nil {
		return err
	}

	// Idempotency keys on POST and PATCH requests (idempotency.go, ADR-0060).
	idempotencyStore, err := newIdempotency(pool, appSettings, a.logger)
	if err != nil {
		return err
	}

	// File storage (storage.go, ADR-0075).
	if a.storage, a.storageURLs, err = newStorage(a.cfg); err != nil {
		return err
	}
	// The hourly log archive collects into it while logs.archive.enabled is
	// on (logarchive.go, ADR-0079).
	a.logArchive.Bind(a.storage, appSettings.logsArchiveEnabled, a.logger)

	// Request minutes and incidents (observability.go, ADR-0064).
	observabilityStore, err := newObservabilityStore(pool)
	if err != nil {
		return err
	}

	defs := jobs.NewDefinitions()
	defineJobs(defs, jobDeps{
		logger:     a.logger,
		recorder:   recorder,
		pool:       pool,
		httpClient: &http.Client{Timeout: 30 * time.Second},
		// a.mailer and a.jobsManager are built below, before any job runs.
		mailer:             mail.SenderFunc(func(ctx context.Context, m mail.Message) error { return a.mailer.Send(ctx, m) }),
		runJob:             func(ctx context.Context, name string) error { _, err := a.jobsManager.RunNow(ctx, name); return err },
		rateLimitCleanup:   limits.store.DeleteExpired,
		idempotencyCleanup: idempotencyStore.DeleteExpired,
		// Request minutes and automatic incidents (ADR-0064).
		observabilityCleanup:   observabilityStore.DeleteBefore,
		observabilityRetention: appSettings.observabilityRetention.Get,
		detectIncidents:        detectIncidents(observabilityStore, appSettings),
		// a.auth, a.orgs and a.jobsManager are built below, before any job runs.
		authCleanup: func(ctx context.Context) (authdomain.CleanupResult, error) { return a.auth.Service().Cleanup(ctx) },
		authRevokeTokens: func(ctx context.Context) (authdomain.RevocationResult, error) {
			return a.auth.Service().RevokeProviderTokens(ctx)
		},
		orgsPurge: func(ctx context.Context) (int, error) { return a.orgs.Service().Purge(ctx) },
		// What the retention job deletes (ADR-0051).
		retentionTargets: []retention.Target{
			{Name: "audit_events", Retention: appSettings.auditRetention.Get, Delete: recorder.DeleteBefore},
			{Name: "settings_history", Retention: appSettings.historyRetention.Get, Delete: a.settings.DeleteHistoryBefore},
			{Name: "flags_history", Retention: appSettings.historyRetention.Get, Delete: a.flags.DeleteHistoryBefore},
			{Name: "job_definition_history", Retention: appSettings.historyRetention.Get, Delete: func(ctx context.Context, before time.Time, limit int) (int64, error) {
				return a.jobsManager.DeleteHistoryBefore(ctx, before, limit)
			}},
		},
	})
	a.jobs, err = jobs.New(pool, workers,
		jobs.WithQueues(map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: a.cfg.JobWorkers}}),
		jobs.WithDefinitions(defs),
		jobs.WithLogger(a.logger.With("source", "jobs")), // the Dev Portal's log sources (ADR-0072)
		jobs.WithTracerProvider(a.tel.TracerProvider()),
	)
	if err != nil {
		return err
	}
	a.jobsManager, err = jobs.NewManager(ctx, pool, a.jobs, recorder, jobs.WithManagerLogger(a.logger.With("source", "jobs")))
	if err != nil {
		return err
	}

	// Modules send email through mailer: it fills the sender from the mail.*
	// runtime settings and queues the message for the mail worker.
	mailer := mail.WithDefaults(jobs.AsyncSender(a.jobs), appSettings.mailDefaults())
	a.mailer = mailer
	warnDefaultSender(ctx, a.logger, a.cfg, appSettings)

	// Organisations: members, org roles (permissions.go), invitations and
	// personal workspaces (ADR-0048). Built before authentication, whose
	// account hooks use it. Invitations per user are limited across
	// instances like the auth limits.
	orgsInvitations, err := limits.store.Limiter("orgs_invitations", func(ctx context.Context) ratelimit.Limit {
		return ratelimit.Per(appSettings.orgsInvitationsPerHour.Get(ctx), time.Hour)
	})
	if err != nil {
		return err
	}
	a.orgs, err = orgsmodule.New(pool, orgsusecase.Config{
		Catalog:             declareOrgPermissions(),
		Recorder:            recorder,
		Emails:              orgslib.NewBrandedEmails(mailer, a.brand()),
		InvitationURL:       appSettings.orgsInvitationURL,
		InvitationTTL:       appSettings.orgsInvitationTTL,
		DeletedOrgRetention: appSettings.orgsDeletedOrgRetention,
		MaxOwnedOrgs:        appSettings.orgsMaxOwned,
		InvitationLimiter:   orgsInvitations,
		Settings:            a.settings, // settings declared OrgOverridable (settings.go)
		Flags:               a.flags,    // organisation members' client flags (flags.go)
		Logger:              a.logger,
	})
	if err != nil {
		return err
	}

	// Authentication: users, sessions and the platform roles that grant ops
	// permissions (permissions.go).
	google, apple, gitHub := a.cfg.Social.providers(a.cfg.ProviderEndpoints)
	a.auth, err = authmodule.New(pool, authusecase.Config{
		Impersonation:           a.cfg.devConsoleOn(), // operators act as a user only in development (ADR-0070)
		LoginLimiter:            limits.login,
		LoginAddressLimiter:     limits.loginAddress,
		MFALimiter:              limits.mfa,
		ReauthLimiter:           limits.reauth,
		CodeLimiter:             limits.code,
		NoticeLimiter:           limits.notice,
		APIKeyLimiter:           limits.apiKey,
		APIKeyMaxTTL:            appSettings.authAPIKeyMaxTTL,
		Google:                  google,
		Apple:                   apple,
		GitHub:                  gitHub,
		PublicURL:               a.cfg.Social.PublicURL,
		ReturnOrigins:           a.cfg.returnOrigins(),
		DefaultReturnTo:         a.cfg.Social.DefaultReturnTo,
		Catalog:                 declarePermissions(),
		Recorder:                recorder,
		Emails:                  authlib.NewBrandedEmails(mailer, a.brand()),
		Keyring:                 a.cfg.keyring(),
		Issuer:                  ServiceName,
		Passkeys:                a.cfg.WebAuthn.passkeys(),
		Logger:                  a.logger.With("source", "auth"),
		SessionIdleTTL:          appSettings.authSessionIdleTTL,
		SessionAbsoluteTTL:      appSettings.authSessionAbsoluteTTL,
		VerificationCodeTTL:     appSettings.authVerificationCodeTTL,
		ResetCodeTTL:            appSettings.authResetCodeTTL,
		DeletedAccountRetention: appSettings.authDeletedAccountRetention,
		UnverifiedAccountTTL:    appSettings.authUnverifiedAccountTTL,
		Hooks:                   orgsHooks{orgs: a.orgs.Service},
		Orgs:                    orgAccess{orgs: a.orgs.Service},
	})
	if err != nil {
		return err
	}

	// Release tracking: this instance records its build and a heartbeat while
	// it runs, listed by /ops/releases (ADR-0040).
	a.releases, err = releases.NewTracker(pool, buildinfo.Read(), releases.WithLogger(a.logger),
		releases.WithRetentionFunc(appSettings.releasesInstanceRetention.Get))
	if err != nil {
		return err
	}
	releaseLog, err := releases.NewStore(pool)
	if err != nil {
		return err
	}
	// This instance counts its requests under its release instance ID.
	a.collector, err = newCollector(observabilityStore, a.releases.InstanceID(), a.logger)
	if err != nil {
		return err
	}
	a.streams, err = newStreams()
	if err != nil {
		return err
	}
	// The dev console's APIs, in development with DEV_CONSOLE_TOKEN
	// (devconsole.go).
	if err := a.buildDevConsole(pool); err != nil {
		return err
	}

	// Business modules such as projects build themselves from these in their
	// module_<name>.go files.
	return a.buildHTTP(services{
		db:          pool,
		recorder:    recorder,
		logger:      a.logger,
		pingMessage: appSettings.pingMessage,
		auth:        a.auth,
		ipLimiter:   limits.ip,
		idempotency: idempotencyStore,
		orgs:        a.orgs,
		ops: opsusecase.Deps{
			Settings: a.settings,
			Flags:    a.flags,
			Jobs:     a.jobsManager,
			Audit:    recorder,
			Releases: releaseLog,
			Mailer:   mailer,
			Mail:     mailInfo(a.cfg, appSettings),
			// What /ops/auth/providers reports (ADR-0045).
			SignInMethods: a.cfg.signInMethods,
			// Test emails each operator may send (rate_limits.go).
			TestEmailLimiter: limits.testEmail,
			// The limiters and their resets for /ops/auth/rate-limits (ADR-0070).
			RateLimits: limits,
			// Suppressed addresses for /ops/mail/suppressions (ADR-0062).
			Suppressions: suppressions,
			// File storage for /ops/storage (ADR-0075).
			Storage: a.storage,
			// Where /ops/storage logs the driver's error (OPS-3).
			Logger: a.logger,
			// Live observability and incidents (ADR-0064).
			Observability:  observabilityStore,
			Incidents:      observabilityStore,
			Streams:        a.streams,
			Reauthenticate: reauthenticate(a.auth),
			// What /ops/system reports (ADR-0051).
			System: systemReporter{pool: pool, health: a.health, tracker: a.releases, started: a.started, workers: a.cfg.JobWorkers},
			// What /ops/retention reports (ADR-0051).
			Retention: retentionReporter{jobs: a.jobsManager, policies: []retentionPolicy{
				{data: "audit_events", setting: appSettings.auditRetention.Key(), retention: appSettings.auditRetention.Get, job: retention.Name, oldest: recorder.Oldest},
				{data: "settings_history", setting: appSettings.historyRetention.Key(), retention: appSettings.historyRetention.Get, job: retention.Name, oldest: a.settings.OldestHistory},
				{data: "flags_history", setting: appSettings.historyRetention.Key(), retention: appSettings.historyRetention.Get, job: retention.Name, oldest: a.flags.OldestHistory},
				{data: "job_definition_history", setting: appSettings.historyRetention.Key(), retention: appSettings.historyRetention.Get, job: retention.Name, oldest: a.jobsManager.OldestHistory},
				{data: "observability_minutes", setting: appSettings.observabilityRetention.Key(), retention: appSettings.observabilityRetention.Get, job: observabilitycleanup.Name, oldest: observabilityStore.Oldest},
				{data: "idempotency_keys", setting: appSettings.idempotencyRetention.Key(), retention: appSettings.idempotencyRetention.Get, job: idempotencycleanup.Name, oldest: idempotencyStore.Oldest},
				{data: "release_instances", setting: appSettings.releasesInstanceRetention.Key(), retention: appSettings.releasesInstanceRetention.Get, enforcedBy: "each instance, when it starts"},
				{data: "deleted_accounts", setting: appSettings.authDeletedAccountRetention.Key(), retention: appSettings.authDeletedAccountRetention.Get, job: authcleanup.Name},
				{data: "unverified_accounts", setting: appSettings.authUnverifiedAccountTTL.Key(), retention: appSettings.authUnverifiedAccountTTL.Get, job: authcleanup.Name},
				{data: "deleted_organisations", setting: appSettings.orgsDeletedOrgRetention.Key(), retention: appSettings.orgsDeletedOrgRetention.Get, job: orgspurge.Name},
			}},
		},
		// The provider's bounce and complaint webhook (infra_mail.go).
		mailEvents: maileventsusecase.Deps{Reader: a.cfg.Mail.webhookReader(), Suppressions: suppressions, Recorder: recorder, Logger: a.logger.With("source", "mail")},
		pingTime:   appFlags.pingTime,
		flags:      a.flags,
		collector:  a.collector,
	})
}

// Run serves HTTP and runs background work until a shutdown signal, then
// shuts down gracefully.
func (a *App) Run(ctx context.Context) error {
	server := httpx.NewServer(a.cfg.Addr, a.handler, httpx.WithErrorLogger(a.logger))

	opts := []lifecycle.Option{
		lifecycle.WithCleanup(a.cleanup),
		lifecycle.WithLogger(a.logger),
		lifecycle.OnShutdown(a.health.SetShuttingDown),
		lifecycle.OnShutdown(a.streams.Close), // live streams would hold the server open
		lifecycle.OnShutdown(a.console.Close), // and so would the dev console's
	}
	if !a.cfg.Production() {
		opts = append(opts, lifecycle.WithDrainDelay(0)) // no load balancer to drain locally
	}

	runners := append([]lifecycle.Runner{server}, a.Workers()...)
	if a.metrics != nil {
		runners = append(runners, a.metrics)
	}

	a.reportSignInMethods(ctx)
	a.logger.InfoContext(ctx, "starting", "addr", "http://"+a.cfg.Addr, "docs_enabled", a.cfg.DocsEnabled, "mail_delivery", a.cfg.MailDelivery, "metrics_addr", a.cfg.MetricsAddr, "dev_console", a.console != nil)
	return lifecycle.Run(ctx, runners, opts...)
}

// Workers returns the background runners: the settings, feature flag and
// job definition listeners, the job client, the release tracker and the
// request collector. Run starts them; tests start them directly.
func (a *App) Workers() []lifecycle.Runner {
	return []lifecycle.Runner{a.settings, a.flags, a.jobs, a.jobsManager, a.releases, a.collector}
}

// Auth returns the authentication service, for tests and commands.
func (a *App) Auth() *authusecase.Service { return a.auth.Service() }

// Orgs returns the organisations service, for tests and commands.
func (a *App) Orgs() *orgsusecase.Service { return a.orgs.Service() }

// Handler returns the HTTP handler, for tests.
func (a *App) Handler() http.Handler { return a.handler }

// Close releases resources without running the server, for tests and
// one-off commands.
func (a *App) Close(ctx context.Context) error { return a.cleanup.Close(ctx) }

// WriteOpenAPI writes the API's OpenAPI document to w. It needs no database.
func WriteOpenAPI(ctx context.Context, cfg Config, w io.Writer) (err error) {
	a, err := newBase(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, a.Close(ctx)) }()
	if err := a.buildHTTP(services{pingMessage: config.Static(defaultPingMessage), pingTime: config.Static(false)}); err != nil {
		return err
	}
	if err := openapi.WriteSpec(w, a.api); err != nil {
		return fmt.Errorf("export openapi: %w", err)
	}
	return nil
}
