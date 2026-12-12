package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dengyie/mangohub/hub/database"
	"github.com/dengyie/mangohub/hub/database/accounts"
	"github.com/dengyie/mangohub/hub/database/auditlog"
	"github.com/dengyie/mangohub/hub/database/clients"
	"github.com/dengyie/mangohub/hub/database/dbcore"
	"github.com/dengyie/mangohub/hub/database/models"
	messageevent "github.com/dengyie/mangohub/hub/database/models/messageEvent"
	d_notification "github.com/dengyie/mangohub/hub/database/notification"
	"github.com/dengyie/mangohub/hub/database/ssh"
	"github.com/dengyie/mangohub/hub/database/tasks"
	"github.com/dengyie/mangohub/hub/database/trafficguard"
	"github.com/dengyie/mangohub/hub/internal/config"
	"github.com/dengyie/mangohub/hub/internal/earnings"
	"github.com/dengyie/mangohub/hub/internal/lifecycle"
	"github.com/dengyie/mangohub/hub/internal/metricstore"
	"github.com/dengyie/mangohub/hub/internal/plugin"
	"github.com/dengyie/mangohub/hub/internal/scheduler"
	"github.com/dengyie/mangohub/hub/utils/geoip"
	logger "github.com/dengyie/mangohub/hub/utils/log"
	"github.com/dengyie/mangohub/hub/utils/messageSender"
	"github.com/dengyie/mangohub/hub/utils/notifier"
	"github.com/dengyie/mangohub/hub/web/api"
	"github.com/dengyie/mangohub/hub/web/oauth"
	recoveryweb "github.com/dengyie/mangohub/hub/web/recovery"
	"github.com/dengyie/mangohub/hub/web/router"
	"github.com/dengyie/mangohub/hub/web/security"
	"github.com/gin-gonic/gin"
)

// ErrRestartRequested is returned after a clean shutdown when a configuration
// change requires the next startup to enter a restricted guide.
var ErrRestartRequested = errors.New("server restart requested")

const (
	// Give in-flight HTTP requests time to finish before the listener closes.
	httpShutdownTimeout = 10 * time.Second
	// Keep an independent budget for report flushing and store teardown. Reusing
	// the HTTP deadline here can skip queued metric writes after a slow request.
	resourceCleanupTimeout = 30 * time.Second
)

// StartBackground starts scheduled work after all stores are ready.
func (a *App) StartBackground() error {
	// Verify database integrity before serving traffic: silent index damage
	// twice made deleted clients reappear in /api/nodes (2026-11-27 and
	// 2026-12-01). The main-DB check is milliseconds on a healthy database;
	// the metric-store quick_check runs in the background so a large store
	// cannot delay the listener.
	runMainDBIntegrityGuard()
	go runMetricStoreIntegrityGuard()
	notifier.InitTrafficGuard()
	registerScheduledWork()
	a.addCleanup("scheduler", func(context.Context) error {
		scheduler.StopAll()
		return nil
	})
	return nil
}

func (a *App) registerReloadHandlers(cors *security.CorsController) {
	a.reload.Register("oauth-provider", func(event config.ConfigEvent) {
		if ok, providerName := config.IsChangedT[string](event, config.OAuthProviderKey); ok {
			if providerName == "" || providerName == "none" {
				providerName = "github"
			}
			oidcProvider, err := database.GetOidcConfigByName(providerName)
			if err != nil {
				logger.Errorf("server", "Failed to get OIDC provider config: %v", err)
				return
			}
			logger.Infof("server", "Using %s as OIDC provider", oidcProvider.Name)
			if err := oauth.LoadProvider(oidcProvider.Name, oidcProvider.Addition); err != nil {
				auditlog.EventLog("error", fmt.Sprintf("Failed to load OIDC provider: %v", err))
			}
		}
	})
	a.reload.Register("geoip-provider", func(event config.ConfigEvent) {
		if event.IsChanged(config.GeoIpProviderKey) {
			go geoip.InitGeoIp()
		}
	})
	a.reload.Register("message-sender", func(event config.ConfigEvent) {
		if event.IsChanged(config.NotificationMethodKey) {
			go messageSender.Initialize()
		}
	})
	a.reload.Register("cors", func(event config.ConfigEvent) { cors.Update(event) })
}

// BuildRouter constructs the normal application router and starts reloads.
func (a *App) BuildRouter() error {
	r := gin.New()
	r.Use(logger.GinLogger(), logger.GinRecovery(), CompressionMiddleware())
	cors := security.NewCorsController(a.settings.CorsOriginCheckEnabled, a.settings.CorsAllowedOrigins)
	// A missing trusted-proxy config silently turns the auth-failure limiter
	// into a fleet-wide kill switch behind nginx/docker; say so at startup.
	security.WarnIfNoTrustedProxies()
	r.Use(cors.Middleware(), security.AuthFailLimiter(), api.IdentityMiddleware(), api.PrivateSiteMiddleware(), noStoreAPIResponses())

	// The recovery UI belongs only to its temporary restricted listener.
	r.GET(recoveryweb.PagePath, func(c *gin.Context) {
		c.Redirect(http.StatusTemporaryRedirect, "/")
	})
	router.Register(r)

	// Plugins are loaded after the router exists so server.route can bind
	// routes; a failed plugin only disables itself and is logged.
	plugin.Init(r)
	if err := plugin.LoadAll(); err != nil {
		logger.ErrorArgs("server", "Failed to load some plugins:", err)
	}
	a.addCleanup("plugins", func(context.Context) error { return plugin.CloseAll() })

	a.registerReloadHandlers(cors)
	a.reload.Start()
	a.engine = r
	return nil
}

// Run starts the normal HTTP server and blocks until shutdown or fatal error.
func (a *App) Run() error {
	// The HTML injector runs outside the hook chain so it sees the final
	// response: plugin hooks can still rewrite the body, then the registered
	// head/body fragments are embedded into every text/html page.
	a.server = &http.Server{Addr: a.listenAddr, Handler: plugin.HTMLInjectHandler(plugin.WrapHandler(a.engine))}
	serverErr := make(chan error, 1)
	logger.Infof("server", "Starting server on %s ...", a.listenAddr)
	go func() {
		if err := a.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErr <- err
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(quit)
	select {
	case err := <-serverErr:
		a.onFatal(err)
		return fmt.Errorf("listen: %w", err)
	case reason := <-lifecycle.RestartRequests():
		logger.Infof("server", "Restarting service for %s", reason)
		if err := a.Shutdown(); err != nil {
			logger.Errorf("server", "Cleanup before restart failed: %v", err)
		}
		return fmt.Errorf("%w: %s", ErrRestartRequested, reason)
	case <-quit:
		return a.Shutdown()
	}
}

// Shutdown stops HTTP first, then releases registered resources in LIFO order.
func (a *App) Shutdown() error {
	if a.dbReady {
		auditlog.Log("", "", "server is shutting down", "info")
	}
	httpCtx, cancelHTTP := context.WithTimeout(context.Background(), httpShutdownTimeout)
	defer cancelHTTP()
	if a.server != nil {
		if err := a.server.Shutdown(httpCtx); err != nil {
			logger.Infof("server", "HTTP server forced to shutdown: %v", err)
		}
	}

	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), resourceCleanupTimeout)
	defer cancelCleanup()
	return a.runCleanups(cleanupCtx)
}

func (a *App) onFatal(err error) {
	if a.dbReady {
		auditlog.Log("", "", "server encountered a fatal error: "+err.Error(), "error")
	}
	ctx, cancel := context.WithTimeout(context.Background(), resourceCleanupTimeout)
	defer cancel()
	if cleanupErr := a.runCleanups(ctx); cleanupErr != nil {
		logger.Errorf("server", "Cleanup after fatal server error failed: %v", cleanupErr)
	}
}

func (a *App) runCleanups(ctx context.Context) error {
	var cleanupErrors []error
	for i := len(a.cleanups) - 1; i >= 0; i-- {
		cleanup := a.cleanups[i]
		if err := cleanup.fn(ctx); err != nil {
			logger.Errorf("server", "cleanup %q failed: %v", cleanup.name, err)
			cleanupErrors = append(cleanupErrors, fmt.Errorf("cleanup %q: %w", cleanup.name, err))
		}
	}
	return errors.Join(cleanupErrors...)
}

func registerScheduledWork() {
	if err := tasks.ReloadPingSchedule(); err != nil {
		logger.ErrorArgs("server", "Failed to reload ping schedule:", err)
	}
	if err := d_notification.ReloadLoadNotificationSchedule(); err != nil {
		logger.ErrorArgs("server", "Failed to reload load notification schedule:", err)
	}
	if err := scheduler.AddFunc("records:cleanup", "@every 30m", cleanupScheduledData); err != nil {
		logger.ErrorArgs("server", "Failed to add cleanup scheduled task:", err)
	}
	if err := scheduler.AddContextFunc("metrics:compact", "@every 5m", true, compactMetricStore); err != nil {
		logger.ErrorArgs("server", "Failed to add metric compact scheduled task:", err)
	}
	if err := scheduler.AddContextFunc("metrics:retention", "@every 1h", true, cleanupMetricStore); err != nil {
		logger.ErrorArgs("server", "Failed to add metric retention scheduled task:", err)
	}
	if err := scheduler.AddFunc("notifier:traffic", "@every 1m", notifier.CheckTraffic); err != nil {
		logger.ErrorArgs("server", "Failed to add traffic notification task:", err)
	}
	if err := scheduler.AddFunc("notifier:traffic-guard", "@every 30s", notifier.CheckTrafficGuard); err != nil {
		logger.ErrorArgs("server", "Failed to add traffic guard task:", err)
	}
	if err := scheduler.AddFunc("notifier:expire", "0 0 9 * * *", notifier.CheckExpireScheduledWork); err != nil {
		logger.ErrorArgs("server", "Failed to add expire notification task:", err)
	}
	if err := scheduler.AddFunc("ssh:tickets:expire", "@every 1m", func() {
		if err := ssh.ExpireStaleTickets(); err != nil {
			logger.Errorf("server", "Failed to expire stale SSH tickets: %v", err)
		}
	}); err != nil {
		logger.ErrorArgs("server", "Failed to add SSH ticket expire task:", err)
	}
	if err := scheduler.AddFunc("db:integrity", "0 0 4 * * *", func() {
		runMainDBIntegrityGuard()
		runMetricStoreIntegrityGuard()
	}); err != nil {
		logger.ErrorArgs("server", "Failed to add database integrity task:", err)
	}
	earnings.StartPoller()
}

// runMainDBIntegrityGuard verifies the main database and the clients index
// consistency, repairing with REINDEX when possible. Unrepaired corruption
// is logged, audit-logged, and pushed to the configured notification
// channel: a hub serving with a ghost row is still better than a hub that
// refuses to start, but the operator must hear about it immediately.
func runMainDBIntegrityGuard() {
	report := dbcore.CheckMainDBIntegrity()
	if !report.OK {
		alertIntegrityFailure("main database", report.Problems)
		return
	}
	if report.Repaired {
		auditlog.EventLog("integrity", "Main database integrity repaired via REINDEX at startup check")
	}
	if report.FKViolations > 0 {
		logger.Warnf("server", "[integrity] foreign_key_check reports %d violation(s)", report.FKViolations)
	}

	indexed, scanned, err := clients.VerifyClientCounts()
	if err != nil {
		logger.Errorf("server", "[integrity] clients count cross-check failed to run: %v", err)
		return
	}
	if indexed != scanned {
		problem := fmt.Sprintf("clients count mismatch: index scan=%d table scan=%d (ghost rows present)", indexed, scanned)
		logger.Errorf("server", "[integrity] %s", problem)
		// integrity_check passed but the counts disagree: rebuild indexes and
		// re-verify once before alerting.
		if repairErr := dbcore.RepairMainDBIndexes(); repairErr != nil {
			logger.Errorf("server", "[integrity] REINDEX repair failed: %v", repairErr)
			alertIntegrityFailure("clients table", []string{problem})
			return
		}
		indexed, scanned, err = clients.VerifyClientCounts()
		if err == nil && indexed == scanned {
			logger.Infof("server", "[integrity] clients index consistency restored (count=%d)", scanned)
			auditlog.EventLog("integrity", "Clients index consistency restored via REINDEX")
			return
		}
		alertIntegrityFailure("clients table", []string{problem})
		return
	}
	logger.Infof("server", "[integrity] main database integrity ok (clients=%d)", scanned)
}

func runMetricStoreIntegrityGuard() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	problems, err := metricstore.CheckStoreIntegrity(ctx)
	if err != nil {
		logger.Errorf("server", "[integrity] metric store quick_check failed to run: %v", err)
		return
	}
	if len(problems) > 0 {
		alertIntegrityFailure("metric store", problems)
		return
	}
	logger.Infof("server", "[integrity] metric store quick_check ok")
}

func alertIntegrityFailure(scope string, problems []string) {
	detail := ""
	if len(problems) > 0 {
		detail = problems[0]
	}
	message := fmt.Sprintf("Database integrity check failed (%s): %s — manual rebuild may be required (see Beszel-Komari §47 SOP)", scope, detail)
	logger.Errorf("server", "[integrity] %s", message)
	auditlog.EventLog("integrity", message)
	_ = messageSender.SendNotification(models.EventMessage{
		Event:   messageevent.Alert,
		Time:    time.Now().UTC(),
		Message: message,
		Emoji:   "⚠️",
	})
}

const taskResultRetentionDays = 30

// taskStaleNullGrace 是 NULL exit_code 任务行的对账宽限期：略大于排队事件
// TTL（5min），确保 agent 重连取队走完正常回传路径后再兜底收敛。
const taskStaleNullGrace = 10 * time.Minute

func cleanupScheduledData() {
	before := time.Now().UTC().Add(-24 * time.Hour * taskResultRetentionDays)
	if err := tasks.ClearTaskResultsByTimeBefore(before); err != nil {
		logger.Errorf("server", "Failed to clean expired task results: %v", err)
	}
	if finalized, err := tasks.FinalizeStaleNullResults(taskStaleNullGrace); err != nil {
		logger.Errorf("server", "Failed to finalize stale null task results: %v", err)
	} else if finalized > 0 {
		logger.Infof("server", "Finalized %d stale task results without agent response", finalized)
	}
	auditlog.RemoveOldLogs()
	accounts.RemoveExpiredSessions()
	if _, err := trafficguard.CleanupOldEvents(time.Now().UTC().Add(-90 * 24 * time.Hour)); err != nil {
		logger.Errorf("server", "Failed to clean expired traffic guard events: %v", err)
	}
}

func compactMetricStore(ctx context.Context) {
	compactCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	written, err := metricstore.Compact(compactCtx, time.Now().UTC())
	if errors.Is(err, metricstore.ErrCompactInProgress) {
		return
	}
	if err != nil {
		logger.Errorf("server", "Failed to compact metric store after writing %d rollup buckets: %v", written, err)
		return
	}
	if written > 0 {
		logger.Infof("server", "Metric store compacted %d rollup buckets", written)
	}
}

func cleanupMetricStore(ctx context.Context) {
	cleanupCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	deleted, err := metricstore.CleanupExpired(cleanupCtx, time.Now().UTC())
	if errors.Is(err, metricstore.ErrCompactInProgress) {
		return
	}
	if err != nil {
		logger.Errorf("server", "Failed to clean expired metric data after deleting %d rows: %v", deleted, err)
		return
	}
	if deleted > 0 {
		logger.Infof("server", "Metric retention cleanup deleted %d rows", deleted)
	}
}
