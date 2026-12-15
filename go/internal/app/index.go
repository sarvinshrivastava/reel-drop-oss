package app

// The entrypoint. Config is validated before anything
// opens a socket, so a misconfigured deploy fails loudly at boot.

import (
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

var bootStarted = time.Now()

// Main boots the service (the `serve` subcommand).
func Main() {
	loadConfig()
	// Capture logs before anything else writes one (logbuffer.go init).
	initLogging()
	if err := assertConfig(); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
	resetServerContexts()
	trustedProxies() // parse TRUSTED_PROXY_IPS once, before any request
	if os.Getenv("MAX_SCHEDULE_HORIZON_DAYS") != "" {
		logWarn("[boot] MAX_SCHEDULE_HORIZON_DAYS is ignored — the horizon is MAX_SCHEDULE_HORIZON_HOURS (%d h). Remove the old setting.",
			config.MAX_SCHEDULE_HORIZON_HOURS)
	}
	// Test-seam names are no longer read; warn so a stale setting is noticed (never log the value).
	for _, name := range []string{"REEL_DROP_TEST_MODE", "GRAPH_BASE_URL_FACEBOOK", "GRAPH_BASE_URL_INSTAGRAM", "IG_REFRESH_URL"} {
		if envStr(name, "") != "" {
			logWarn("[boot] %s is ignored — test-only settings are no longer read from the environment. Remove it.", name)
		}
	}
	if err := openDb(); err != nil {
		fmt.Fprintln(os.Stderr, "[boot] database failed to open: "+err.Error())
		os.Exit(1)
	}
	logSecretStoreBoot()
	if err := reconcileSecretsBackend(); err != nil {
		fmt.Fprintln(os.Stderr, "[boot] "+err.Error())
		os.Exit(1)
	}
	// Agent tokens (hashed, SQLite) → the in-memory auth maps.
	loadAgents()

	// Reels left "processing" by the previous process.
	convertOrphanedProcessing(nowMs())

	// Captions are mandatory: fail scheduled reels stored without one.
	runCaptionSweepOnce()

	// ACCOUNT BOOT: read the manifest; when available, the full per-account
	// token init. Unavailable → nothing here; the first recovery runs the
	// same init. Fail-soft and bounded — never blocks the port from opening.
	initAccountRegistry()
	if registrySnapshot().Mode == "manifest" {
		initManifestTokenHolders(nil, true)
	}

	server := startServer()
	goDetached("http server", func() {
		if err := server.ListenAndServe(); err != nil && !isShuttingDown() {
			logError("[boot] server failed: %s", err.Error())
			os.Exit(1)
		}
	})
	logInfo("[boot] port open %d ms after process start", time.Since(bootStarted).Milliseconds())

	// Scheduler: claim due `scheduled` reels on a tick loop. With
	// SCHEDULERS_EXTERNAL naming "publish", external scheduler drives the tick.
	var stopScheduler func()
	if isExternal("publish") {
		stopScheduler = startExternalPublishMode(nowMs())
	} else {
		stopScheduler = startScheduler()
	}
	var external []string
	for _, name := range schedulerNames {
		if isExternal(name) {
			external = append(external, name)
		}
	}
	if len(external) > 0 {
		logInfo("[boot] schedulers external: %s", joinStrings(external, ", "))
	} else {
		logInfo("[boot] schedulers external: none")
	}
	// A PLR token problem never blocks boot: the affected schedulers run
	// in-process. One page.
	if plrProblems := plrConfigProblems(); len(plrProblems) > 0 {
		requested := sortedKeys(externalRequested())
		reqStr := "none"
		if len(requested) > 0 {
			reqStr = joinStrings(requested, ", ")
		}
		logError("[boot] PLR token problem (requested external: %s): %s", reqStr, joinStrings(plrProblems, " | "))
		notifyFail("reel-drop: PLR token problem",
			joinStrings(plrProblems, "\n")+
				"\nAffected schedulers run in-process. If the external scheduler jobs are enabled, disable them until the token is fixed "+
				"(every run 404s and pages). Fix vault key reel-drop/REEL_DROP_PLR_CALLBACK_TOKEN(_NEXT) and redeploy.")
	}

	// Insights poller. Fail-soft: a DB that will not open marks insights
	// "failed" (routes 503) and pages — publishing is never affected.
	stopPoller := func() {}
	if !config.INSIGHTS_ENABLED {
		setInsightsState("disabled", "")
		logInfo("[boot] insights disabled (INSIGHTS_ENABLED=off)")
	} else {
		if err := igOpenInsightsDb(config.INSIGHTS_DB_PATH); err != nil {
			reason := err.Error()
			setInsightsState("failed", reason)
			logError("[boot] insights failed to start: %s", reason)
			notifyFail("Insights failed to start", reason)
			notifyAgents("Insights unavailable", "other — insights failed to start; ops has been paged. Publishing is unaffected.")
		} else {
			if isExternal("insights") {
				logInfo("[boot] insights sweeps driven by external scheduler")
			} else {
				stopPoller = igStartPoller()
			}
			setInsightsState("on", "")
		}
	}

	// Legacy single-account mode is gone: a stranded legacy refresh write
	// (meta key `token_pending_write`, no account prefix) would hold a
	// refreshed token that never reached the vault. Page once per boot.
	if _, ok := getMeta(appCtx, "token_pending_write"); ok {
		msg := "Meta key token_pending_write (legacy single-account) is set: it holds a refreshed IG token that never " +
			"reached the vault. Copy it into the default account's vault key, then delete the meta row."
		logError("[boot] %s", msg)
		notifyFail("Legacy token write stranded", msg)
	}

	if registrySnapshot().Mode == "manifest" {
		// Resolve + cache each account's id at boot.
		for _, act := range manifestContexts() {
			act := act
			if !hasIgToken(act.TokenAccountCtx) {
				logWarn("[boot] account %q has no token — uploads targeting it will be rejected until provisioned.", act.Slug)
				continue
			}
			safeGo("boot account resolve "+act.Slug, func() {
				a, err := getAccount(act)
				if err != nil {
					logError("[boot] account %q resolution failed: %s", act.Slug, err.Error())
					return
				}
				if a.Username != "" {
					logInfo("[boot] account %q connected to %s", act.Slug, a.Username)
				} else {
					logInfo("[boot] account %q connected to %s", act.Slug, a.ID)
				}
			})
		}
	} else {
		logWarn("[boot] Instagram accounts UNAVAILABLE — uploads are paused until the manifest reads again.")
	}

	// Storage budget: hourly video janitor + daily SQLite shed, and one early
	// run after boot.
	const storageIntervalMs = 60 * 60 * 1000
	const storageFirstRunMs = 10 * 60 * 1000
	stopStorageTimers := func() {}
	if !isExternal("storage") {
		stop := make(chan struct{})
		safeGo("storage timers", func() {
			first := time.NewTimer(storageFirstRunMs * time.Millisecond)
			ticker := time.NewTicker(storageIntervalMs * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					first.Stop()
					return
				case <-loopCtx.Done():
					first.Stop()
					return
				case <-first.C:
					runStorageMaintenance(nowMs())
				case <-ticker.C:
					runStorageMaintenance(nowMs())
				}
			}
		})
		var stopOnce sync.Once
		stopStorageTimers = func() { stopOnce.Do(func() { close(stop) }) }
	} else {
		logInfo("[boot] storage maintenance driven by external scheduler")
	}

	logInfo("[boot] %s listening on :%d", config.SERVICE_NAME, config.PORT)

	// Shutdown hand-off: no new work, a short grace for what is in flight.
	registerStopper("scheduler", stopScheduler)
	registerStopper("storage timers", stopStorageTimers)
	if isExternal("refresh") || isExternal("storage") {
		registerStopper("external scheduler job fallback", startJobFallback(nowMs()))
	}
	registerStopper("insights poller", func() {
		stopPoller()
		setInsightsState("disabled", "")
	})
	registerDrain("publishes", func(graceMs int64) error {
		stillActive := drainActivePublishes(graceMs)
		if len(stillActive) > 0 {
			logWarn("[shutdown] %d publish(es) still in flight: %s. Those not yet at the publish call send nothing and the next boot resumes them; one cut off during the call is failed by the next boot as outcome unknown (a retry checks Instagram).",
				len(stillActive), joinStrings(stillActive, ", "))
		}
		return nil
	})
	registerDrain("insights sweep", func(graceMs int64) error {
		deadline := nowMs() + graceMs
		for igIsSweepBusy() && nowMs() < deadline {
			time.Sleep(100 * time.Millisecond)
		}
		if igIsSweepBusy() {
			// Leave the DB open: closing it under the sweep would throw
			// mid-write. WAL keeps every committed row.
			logWarn("[shutdown] insights sweep still running after %d ms — exiting without closing insights.db", graceMs)
		} else {
			igCloseDb()
		}
		return nil
	})
	registerDrain("external scheduler async runs", func(graceMs int64) error {
		drainAsyncRuns(graceMs)
		return nil
	})

	onSignal := func(sig string) {
		goDetached("shutdown", func() {
			beginShutdown(sig, config.SHUTDOWN_GRACE_MS, func() { _ = server.Close() }, func(code int) { os.Exit(code) })
		})
	}
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	for sig := range sigCh {
		onSignal(sig.String())
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
