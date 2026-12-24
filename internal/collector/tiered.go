// Copyright (c) 2026 Develeap
// SPDX-License-Identifier: MIT

package collector

import (
	"context"
	"log/slog"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	hyperping "github.com/hyperping/hyperping-go"
)

// tieredRefresher owns the three independent HOT/WARM/COLD refresh loops
// and the atomic snapshot pointers they publish.
//
// One goroutine per tier, each driven by its own time.Ticker; per-tier
// failure isolation is achieved by abort-before-Store (a tier that errors
// before publishing leaves the previous snapshot pointer untouched).
// Readers do three atomic Load()s and stitch via buildCollectorSnapshot;
// cross-tier torn reads are benign because each tier's data is independent.
type tieredRefresher struct {
	api            HyperpingAPI
	mcp            *hyperping.MCPClient
	logger         *slog.Logger
	excludePattern *regexp.Regexp
	mcpMetrics     *MCPMetrics

	hotTTL  time.Duration
	warmTTL time.Duration
	coldTTL time.Duration

	// Per-tier disable flags. Zero-value (false, false, false) means
	// "all enabled", which is the backward-compat default for callers
	// that construct tieredRefresher{} literals without populating these
	// fields (notably the existing collector tests). main.parseConfig
	// flips warmDisabled/coldDisabled to true for a project whose
	// cache: block sets the corresponding <tier>Enabled: false. A
	// disabled tier launches no goroutine in start, performs zero API
	// calls, and leaves its snapshot pointer nil. HOT must remain
	// enabled (enforced upstream at parse time); hotDisabled is carried
	// for symmetry but is always false in normal operation.
	hotDisabled  bool
	warmDisabled bool
	coldDisabled bool

	// startedAt anchors the data age of a tier that has never succeeded, so
	// hyperping_data_age_seconds (and HyperpingDataStale) still covers a
	// tier failing from boot. Zero (test literals) disables that fallback.
	startedAt time.Time

	// mcpBackoffBase is the base 429 backoff delay shared with the legacy
	// path via callMcpWithBackoff; zero means the default.
	mcpBackoffBase time.Duration

	// mcpBudget paces the project's MCP calls (shared with the Collector);
	// nil means no pacing.
	mcpBudget *MCPBudget
	apiQuota  *APIQuota
	mcpWarn   warnLimiter
	// anomalyCursor rotates which monitors a budget-limited warm refresh
	// covers first; guarded by warmMu.
	anomalyCursor int

	// outageFailStreak counts consecutive refreshHot ticks whose ListOutages
	// failed; guarded by hotMu. See maxOutageRetentionTicks.
	outageFailStreak int
	// maintFailStreak is the same for ListMaintenance; guarded by hotMu.
	maintFailStreak int

	// periods is the per-collector list of configured SLA report windows.
	// The cold-tier refresh uses this to decide which long-window reports
	// to fetch and which per-period MTTA/MTTR calls to make. The warm
	// tier ignores periods today (warm always fetches the 24h slice in
	// the legacy shape); a future change could swap to a period-driven
	// warm fetch without affecting the tiered.go public surface.
	periods []string

	hot  atomic.Pointer[hotSnapshot]
	warm atomic.Pointer[warmSnapshot]
	cold atomic.Pointer[coldSnapshot]

	// hotReady latches true after the first successful HOT refresh.
	// IsReady() reads this to gate /readyz on HOT freshness only — WARM
	// and COLD lag is expected during the post-boot cold-start window.
	hotReady atomic.Bool

	// Last-success unix-seconds per tier.
	hotLastSuccess  atomic.Int64
	warmLastSuccess atomic.Int64
	coldLastSuccess atomic.Int64

	// hotLastFailed records whether the most recent HOT refresh attempt hit
	// a fatal error. The previous snapshot is retained on failure, so its
	// presence alone cannot tell whether the latest scrape worked; this
	// feeds hyperping_scrape_success. Inverted so the zero value means
	// "healthy" for tieredRefresher{} literals in tests.
	hotLastFailed atomic.Bool

	// Per-tier refresh mutexes serialize overlapping refreshes. Tickers
	// should not overlap under healthy conditions, but a slow refresh can
	// race the next tick; the mutex defends the snapshot build/store
	// sequence against that case.
	hotMu  sync.Mutex
	warmMu sync.Mutex
	coldMu sync.Mutex
}

// maxOutageRetentionTicks bounds how many consecutive hot ticks (hence
// hot TTLs) a failing ListOutages may keep serving the previous outage set.
// 5 rides out a few minutes of API trouble at the default 60s hot TTL
// without letting hyperping_outage_active stay frozen for long.
const maxOutageRetentionTicks = 5

// start launches one goroutine per enabled tier and blocks until ctx is
// cancelled. HOT runs an eager initial refresh in-band (so /readyz can flip
// on as soon as start returns the boot path to the caller) before its
// ticker is installed.
//
// v1.8.1: WARM and COLD also run an eager refresh, but inside their own
// goroutines so the caller is not blocked on the slow paths. Each tier's
// goroutine performs ONE refresh before entering the ticker loop, so
// freshly started exporters publish all three tiers in seconds rather
// than waiting up to warmTTL/coldTTL for the first tick. Per-tier
// mutexes (warmMu/coldMu) defend against the unlikely overlap between a
// slow eager refresh and the first scheduled tick.
//
// On ctx cancellation start returns after every tier goroutine exits its
// select loop. Each tier's refresh function holds a per-tier mutex, so an
// in-progress refresh completes before the goroutine returns. Ctx
// cancellation during an eager WARM/COLD refresh propagates into the
// underlying API/MCP calls so no goroutine leak results.
func (t *tieredRefresher) start(ctx context.Context) {
	// Eager initial HOT refresh: blocks until either HOT publishes a
	// snapshot or ctx is cancelled. This mirrors the legacy Collector.Start
	// behaviour (Refresh runs once before the ticker) so /readyz semantics
	// stay the same: ready latches as soon as the first HOT succeeds.
	if !t.hotDisabled {
		initCtx, cancelInit := context.WithTimeout(ctx, 30*time.Second)
		t.refreshHot(initCtx)
		cancelInit()
	}

	var wg sync.WaitGroup
	// Only launch a goroutine per enabled tier. A disabled tier issues
	// zero API calls and leaves its snapshot pointer at nil; the
	// stitcher in buildCollectorSnapshot already tolerates a nil
	// pointer so the read path needs no further change.
	if !t.hotDisabled {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(t.hotTTL)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					t.refreshHot(ctx)
				}
			}
		}()
	}

	if !t.warmDisabled {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Eager pre-ticker refresh so warm-tier data is available
			// soon after start, not after the first warmTTL elapses.
			t.refreshWarm(ctx)
			if ctx.Err() != nil {
				return
			}
			ticker := time.NewTicker(t.warmTTL)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					t.refreshWarm(ctx)
				}
			}
		}()
	}

	if !t.coldDisabled {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Eager pre-ticker refresh so cold-tier (long-window SLA)
			// data is available soon after start, not after the first
			// coldTTL elapses.
			t.refreshCold(ctx)
			if ctx.Err() != nil {
				return
			}
			ticker := time.NewTicker(t.coldTTL)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					t.refreshCold(ctx)
				}
			}
		}()
	}

	wg.Wait()
}

// newTieredRefresher constructs a tieredRefresher from a Collector's wired
// dependencies. The collector parameter is the source of truth for shared
// state (logger, exclude pattern, MCP metrics counter); per-tier TTLs and
// the MCP client are supplied explicitly so the constructor signature
// reflects exactly what tiered mode adds beyond the legacy mode.
func newTieredRefresher(c *Collector, hotTTL, warmTTL, coldTTL time.Duration) *tieredRefresher {
	return &tieredRefresher{
		api:            c.api,
		mcp:            c.mcp,
		logger:         c.logger,
		excludePattern: c.excludePattern,
		mcpMetrics:     c.mcpMetrics,
		hotTTL:         hotTTL,
		warmTTL:        warmTTL,
		coldTTL:        coldTTL,
		periods:        c.periods,
		startedAt:      time.Now(),
		mcpBackoffBase: c.mcpBackoffBase,
		mcpBudget:      c.mcpBudget,
		apiQuota:       c.apiQuota,
		// Default *Disabled to zero (i.e. all tiers enabled). NewCollector
		// flips warm/cold *Disabled to true only when the Collector's
		// WithTierEnable option set the corresponding *Enabled flag to
		// false. Test callers that construct tieredRefresher{} literals
		// inherit the zero-value "all enabled" default from Go.
	}
}

// refreshHot fetches the HOT-tier endpoints (monitors, healthchecks,
// incidents, active outages, active maintenance) in parallel, applies the
// exclusion filter, and publishes a new hotSnapshot. On a fatal HOT
// failure (monitors or healthchecks error) the previous snapshot pointer
// is left intact and the function returns without storing.
//
// "Active" is enforced two ways:
//   - ListOutages is called with hyperping.WithStatus("ongoing"), so the
//     server returns only currently-ongoing outages and the per-tick
//     payload stays small.
//   - ListMaintenance is the full account-wide list (the SDK does not
//     support a server-side status filter), filtered locally to
//     Status == "ongoing" before being stored in the snapshot.
func (t *tieredRefresher) refreshHot(ctx context.Context) {
	t.hotMu.Lock()
	defer t.hotMu.Unlock()

	start := time.Now()

	var (
		monitors          []hyperping.Monitor
		healthchecks      []hyperping.Healthcheck
		incidents         []hyperping.Incident
		outages           []hyperping.Outage
		fullMaintenance   []hyperping.Maintenance
		monErr            error
		hcErr             error
		incErr            error
		outErr            error
		maintErr          error
		wg                sync.WaitGroup
	)

	wg.Add(5)
	go func() { defer wg.Done(); monitors, monErr = t.api.ListMonitors(ctx) }()
	go func() { defer wg.Done(); healthchecks, hcErr = t.api.ListHealthchecks(ctx) }()
	go func() { defer wg.Done(); incidents, incErr = t.api.ListIncidents(ctx) }()
	go func() {
		defer wg.Done()
		outages, outErr = t.api.ListOutages(ctx, hyperping.WithStatus("ongoing"))
	}()
	go func() { defer wg.Done(); fullMaintenance, maintErr = t.api.ListMaintenance(ctx) }()
	wg.Wait()

	// Fatal failures: leave the previous HOT snapshot in place and exit.
	if monErr != nil {
		t.logger.Error("hot tier failed: list monitors", "tier", "hot", "error", monErr)
		t.hotLastFailed.Store(true)
		return
	}
	if hcErr != nil {
		t.logger.Error("hot tier failed: list healthchecks", "tier", "hot", "error", hcErr)
		t.hotLastFailed.Store(true)
		return
	}
	// Non-fatal: incident / maintenance errors keep the rest of the
	// snapshot with the affected slice emptied.
	//
	// An outage-list error instead retains the previous outage set: an
	// empty set would report hyperping_outage_active=0 and resolve live
	// alerts on an API blip, which is worse than serving a one-tick-old
	// outage list (legacy mode retains stale data the same way).
	//
	// Retention is bounded: after maxOutageRetentionTicks consecutive
	// failures the previous set is stale beyond trust, so it is dropped and
	// the cycle reports scrape_success=0. Clearing alone would read as "no
	// outages" and silently resolve alerts; the scrape failure keeps the
	// unknown state visible (and inhibits downstream alerts per the
	// documented Alertmanager rules).
	outagesUnknown := false
	if outErr != nil {
		t.outageFailStreak++
		outages = nil
		if t.outageFailStreak > maxOutageRetentionTicks {
			outagesUnknown = true
			t.logger.Error("hot tier list outages keeps failing; dropping retained outage set", "tier", "hot",
				"consecutive_failures", t.outageFailStreak, "error", outErr)
		} else {
			t.logger.Warn("hot tier list outages failed; retaining previous outage set", "tier", "hot",
				"consecutive_failures", t.outageFailStreak, "error", outErr)
			if prev := t.hot.Load(); prev != nil {
				outages = prev.activeOutages
			}
		}
	} else {
		t.outageFailStreak = 0
	}
	if incErr != nil {
		t.logger.Warn("hot tier list incidents failed", "tier", "hot", "error", incErr)
		incidents = nil
	}
	// A maintenance-list error retains the previous active windows, bounded
	// like outages: an empty list would set in_maintenance=0 for every
	// monitor and let HyperpingMonitorDown page for monitors under
	// maintenance. Past the bound the state is unknown: dropped, and the
	// cycle reports scrape_success=0.
	var retainedMaintenance []hyperping.Maintenance
	maintUnknown := false
	if maintErr != nil {
		t.maintFailStreak++
		fullMaintenance = nil
		if t.maintFailStreak > maxOutageRetentionTicks {
			maintUnknown = true
			t.logger.Error("hot tier list maintenance keeps failing; dropping retained maintenance windows", "tier", "hot",
				"consecutive_failures", t.maintFailStreak, "error", maintErr)
		} else {
			t.logger.Warn("hot tier list maintenance failed; retaining previous maintenance windows", "tier", "hot",
				"consecutive_failures", t.maintFailStreak, "error", maintErr)
			if prev := t.hot.Load(); prev != nil {
				retainedMaintenance = prev.activeMaintenance
			}
		}
	} else {
		t.maintFailStreak = 0
	}

	// Apply exclusion filter before computing the snapshot so excluded
	// monitors do not appear in monitor/outage indices.
	kept, excluded := filterMonitorsByName(monitors, t.excludePattern)
	var includedUUIDs map[string]struct{}
	if len(excluded) > 0 {
		includedUUIDs = make(map[string]struct{}, len(kept))
		for _, m := range kept {
			includedUUIDs[m.UUID] = struct{}{}
		}
		outages = filterOutagesByMonitorUUID(outages, includedUUIDs)
	}

	// Filter maintenance to active windows locally; the SDK has no
	// server-side status filter for ListMaintenance.
	activeMaintenance := make([]hyperping.Maintenance, 0, len(fullMaintenance))
	for _, w := range fullMaintenance {
		if w.Status == "ongoing" {
			activeMaintenance = append(activeMaintenance, w)
		}
	}
	if maintErr != nil {
		activeMaintenance = append(activeMaintenance, retainedMaintenance...)
	}

	snap := &hotSnapshot{
		monitors:          kept,
		healthchecks:      healthchecks,
		incidents:         incidents,
		activeOutages:     outages,
		activeMaintenance: activeMaintenance,
		excludedCount:     len(excluded),
		refreshedAt:       time.Now(),
		scrapeDur:         time.Since(start),
	}
	t.hot.Store(snap)
	t.hotReady.Store(true)
	t.hotLastFailed.Store(outagesUnknown || maintUnknown)
	t.hotLastSuccess.Store(snap.refreshedAt.Unix())

	t.logger.Info("hot tier refreshed",
		"tier", "hot",
		"monitors", len(kept),
		"healthchecks", len(healthchecks),
		"active_outages", len(outages),
		"active_maintenance", len(activeMaintenance),
		"excluded", len(excluded),
		"duration", snap.scrapeDur,
	)
}

// refreshWarm fetches WARM-tier endpoints in parallel: the 24h SLA report
// for all monitors, the full maintenance list, and MCP per-monitor metrics
// (response time, MTTA, anomalies) plus the global alert count. When every
// source fails (reports, maintenance, and every MCP call or no MCP client)
// the previous WARM snapshot and its refreshedAt are left intact so
// hyperping_data_age_seconds keeps growing. Any single surviving source
// publishes a (possibly partial) snapshot. Per-monitor
// MCP failures are non-fatal and degrade gracefully via stale-value carry
// from the previous WARM snapshot.
func (t *tieredRefresher) refreshWarm(ctx context.Context) {
	t.warmMu.Lock()
	defer t.warmMu.Unlock()

	// WARM depends on the HOT monitor list to know which uuids to fetch
	// per-monitor MCP metrics for. If HOT has not run yet, skip this tick;
	// WARM will catch up on its next tick after HOT publishes.
	hot := t.hot.Load()
	var monitors []hyperping.Monitor
	if hot != nil {
		monitors = hot.monitors
	}

	now := time.Now().UTC()
	from24h := now.Add(-24 * time.Hour).Format(time.RFC3339)
	to24h := now.Format(time.RFC3339)

	var (
		report24h       []hyperping.MonitorReport
		fullMaintenance []hyperping.Maintenance
		mcp             mcpData
		reportErr       error
		maintErr        error
		mcpErr          error
		wg              sync.WaitGroup
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		report24h, reportErr = t.api.ListMonitorReports(ctx, from24h, to24h)
	}()
	go func() {
		defer wg.Done()
		fullMaintenance, maintErr = t.api.ListMaintenance(ctx)
	}()
	go func() {
		defer wg.Done()
		mcp, mcpErr = t.fetchMcpDataForTier(ctx, monitors, "warm")
	}()
	wg.Wait()

	// Apply exclusion filter so excluded uuids do not appear in MCP maps
	// or the report slice.
	if t.excludePattern != nil && len(monitors) > 0 {
		includedUUIDs := make(map[string]struct{}, len(monitors))
		for _, m := range monitors {
			includedUUIDs[m.UUID] = struct{}{}
		}
		report24h = filterReportsByMonitorUUID(report24h, includedUUIDs)
		mcp.responseTime = filterUUIDMap(mcp.responseTime, includedUUIDs)
		mcp.mtta = filterUUIDMap(mcp.mtta, includedUUIDs)
		mcp.anomalyCount = filterUUIDMap(mcp.anomalyCount, includedUUIDs)
		mcp.anomalyScore = filterUUIDMap(mcp.anomalyScore, includedUUIDs)
	}

	// When every source failed there is nothing fresh to publish. Keep the
	// previous snapshot (and its refreshedAt) so hyperping_data_age_seconds
	// keeps growing instead of resetting to 0 on an empty snapshot. A
	// missing MCP client contributes no data, so it counts as failed.
	// fetchMcpDataForTier never returns an error (per-call failures only
	// mark the result partial), so MCP success is judged by whether at
	// least one call succeeded.
	mcpFresh := t.mcp != nil && mcp.succeeded > 0
	if reportErr != nil && maintErr != nil && !mcpFresh {
		t.logger.Warn("warm tier produced no fresh data; retaining stale snapshot", "tier", "warm",
			"reports_error", reportErr, "maintenance_error", maintErr, "mcp_configured", t.mcp != nil)
		return
	}

	// Surface fetch errors but keep the rest of the snapshot. Otherwise a
	// partial WARM snapshot is more useful than no WARM snapshot at all,
	// because the stitcher in buildCollectorSnapshot tolerates empty
	// per-WARM fields.
	if reportErr != nil {
		t.logger.Warn("warm tier list reports (24h) failed", "tier", "warm", "error", reportErr)
		report24h = nil
	}
	if maintErr != nil {
		t.logger.Warn("warm tier list maintenance failed", "tier", "warm", "error", maintErr)
		fullMaintenance = nil
	}
	if mcpErr != nil {
		t.logger.Warn("warm tier fetch mcp data failed", "tier", "warm", "error", mcpErr)
	}

	snap := &warmSnapshot{
		responseTime: mcp.responseTime,
		mtta:         mcp.mtta,
		anomalyCount: mcp.anomalyCount,
		anomalyScore: mcp.anomalyScore,
		totalAlerts:  mcp.totalAlerts,
		report24h:    report24h,
		maintenance:  fullMaintenance,
		refreshedAt:  time.Now(),
	}
	t.warm.Store(snap)
	t.warmLastSuccess.Store(snap.refreshedAt.Unix())

	t.logger.Info("warm tier refreshed",
		"tier", "warm",
		"monitors", len(monitors),
		"reports_24h", len(report24h),
		"maintenance", len(fullMaintenance),
		"mcp_partial", mcp.partial,
		"alerts", mcp.totalAlerts,
	)
}

// refreshCold fetches the COLD-tier endpoints for every cold-mapped
// period configured on this refresher. The legacy 7d + 30d windows are
// always fetched when t.periods is empty (backward compat for test
// callers constructing tieredRefresher{} literals); otherwise the
// concrete cold-mapped subset of t.periods drives the fan-out.
//
// Per-window report errors leave that window's slice nil but the snapshot
// is still published with the survivors. Per-period MTTA/MTTR failures
// leave the corresponding map entry nil and degrade emission to skip the
// (uuid, period) series. When every report fetch failed the snapshot is
// not stored (previous snapshot kept) so /metrics continues serving stale
// cold-tier data.
func (t *tieredRefresher) refreshCold(ctx context.Context) {
	t.coldMu.Lock()
	defer t.coldMu.Unlock()

	now := time.Now().UTC()
	to := now

	// coldPeriods are the period tokens this refresher is responsible
	// for. Empty t.periods means a test caller did not configure
	// periods; fall back to the legacy 7d+30d set so existing tiered_test
	// expectations keep passing.
	coldPeriods := make([]string, 0, len(t.periods))
	if len(t.periods) == 0 {
		coldPeriods = append(coldPeriods, "7d", "30d")
	} else {
		for _, p := range t.periods {
			if PeriodTier(p) == "cold" {
				coldPeriods = append(coldPeriods, p)
			}
		}
	}

	var (
		mu              sync.Mutex
		wg              sync.WaitGroup
		reportsByPeriod = make(map[string][]hyperping.MonitorReport, len(coldPeriods))
		mttaByPeriod    = make(map[string]map[string]float64, len(coldPeriods))
		anyReportOK     bool
	)
	// MCP calls run under a deadline when a budget is set, so a paused or
	// full budget cannot hold the cold refresh (and its REST reports) for
	// longer than half the cold interval.
	mcpRun := newMcpCycle(ctx, t.mcpBudget, t.coldTTL)
	defer mcpRun.stop()
	prevCold := t.cold.Load()

	for _, period := range coldPeriods {
		dur, ok := reportDurations[period]
		if !ok {
			// Defensive: a period token validated by main is always in
			// the table, but the refresher constructor accepts any
			// slice. Skip unknown tokens rather than crashing.
			continue
		}
		from := now.Add(-dur).Format(time.RFC3339)
		toStr := to.Format(time.RFC3339)

		wg.Add(1)
		go func(p, fromStr, toStr string) {
			defer wg.Done()
			rep, err := t.api.ListMonitorReports(ctx, fromStr, toStr)
			if err != nil {
				t.logger.Warn("cold tier list reports failed", "tier", "cold", "period", p, "error", err)
				return
			}
			mu.Lock()
			reportsByPeriod[p] = rep
			anyReportOK = true
			mu.Unlock()
		}(period, from, toStr)

		// MTTA per period: one call per period that fans out across all
		// HOT-known monitor UUIDs.
		//
		// v1.8.1 fix: MCP get_monitor_mtta requires an explicit non-empty
		// monitor_uuids list to return per-monitor entries. An empty
		// uuids slice yields {monitors:[], totalAcknowledged:0, mtta:0}
		// (project-level aggregate only), which silently collapsed every
		// cold MTTA series in pre-1.8.1. UUIDs are sourced from the HOT
		// snapshot via currentMonitorUUIDs(); when HOT has not yet
		// published (cold-start race) the call is skipped and recovers
		// on the next cold tick.
		if t.mcp != nil {
			uuids := t.currentMonitorUUIDs()
			from := now.Add(-dur)
			toT := now

			if len(uuids) == 0 {
				t.logger.Debug("cold tier mcp mtta skipped: HOT snapshot has no monitors yet",
					"tier", "cold", "period", period)
			} else {
				wg.Add(1)
				go func(p string, uuidArg []string) {
					defer wg.Done()
					var resp *hyperping.MonitorMttaResponse
					err := t.callMcp(mcpRun.ctx, func(callCtx context.Context) (callErr error) {
						resp, callErr = t.mcp.GetMonitorMtta(callCtx, from, toT, uuidArg...)
						return callErr
					})
					if err != nil || resp == nil {
						// Failed, skipped by the budget or cut off by the
						// deadline: keep the previous window's values so
						// the series don't vanish until the next success.
						if prevCold != nil && prevCold.mttaByPeriod[p] != nil {
							mu.Lock()
							mttaByPeriod[p] = prevCold.mttaByPeriod[p]
							mu.Unlock()
						}
						switch {
						case err == nil:
						case mcpRun.failed(err):
							t.warnMcpFailure("cold", "get_monitor_mtta", len(uuidArg), err, "period", p)
						default:
							t.logger.Debug("cold tier mcp mtta deferred by the MCP call budget", "tier", "cold", "period", p, "error", err)
						}
						return
					}
					m := make(map[string]float64, len(resp.Monitors))
					for _, e := range resp.Monitors {
						m[e.UUID] = e.Mtta
					}
					mu.Lock()
					mttaByPeriod[p] = m
					mu.Unlock()
				}(period, uuids)
			}

			// Note: MTTR for cold-tier periods is sourced from the
			// per-period MonitorReport's r.MTTR field at emit time
			// (see emitReportMetrics). No separate MCP per-period MTTR
			// fetch is issued here: the reports endpoint already carries
			// MTTR per window and adding an MCP call per period would
			// cost +P MCP calls per cold tick against the rate-limit
			// budget for zero new data.
			_ = period
		}
	}
	wg.Wait()
	if t.mcpMetrics != nil {
		t.mcpMetrics.CallsDeferredTotal.Add(float64(mcpRun.deferred.Load()))
	}

	// If every report fetch failed we have no fresh report data; leave
	// the previous snapshot pointer in place so /metrics keeps serving
	// stale COLD data. MTTA/MTTR-only freshness is not enough to
	// publish a new snapshot because the per-monitor SLA gauges depend
	// on the report slice.
	if !anyReportOK {
		t.logger.Warn("cold tier produced no fresh report data; retaining stale snapshot", "tier", "cold")
		return
	}

	// Apply exclusion filter to every window. The COLD tier does not see
	// the HOT monitor list directly, so an "included uuids" set has to
	// come from the HOT snapshot if available; absence falls back to no
	// filtering (cold-start window).
	if t.excludePattern != nil {
		if hot := t.hot.Load(); hot != nil && len(hot.monitors) > 0 {
			includedUUIDs := make(map[string]struct{}, len(hot.monitors))
			for _, m := range hot.monitors {
				includedUUIDs[m.UUID] = struct{}{}
			}
			for p, rep := range reportsByPeriod {
				reportsByPeriod[p] = filterReportsByMonitorUUID(rep, includedUUIDs)
			}
			for p, m := range mttaByPeriod {
				mttaByPeriod[p] = filterUUIDMap(m, includedUUIDs)
			}
		}
	}

	// Populate legacy fields for backward compat with existing tests
	// that read coldSnapshot.report7d / report30d directly. The
	// stitcher prefers reportsByPeriod when non-nil so this is a
	// dual-write to keep both readers consistent.
	snap := &coldSnapshot{
		reportsByPeriod: reportsByPeriod,
		mttaByPeriod:    mttaByPeriod,
		report7d:        reportsByPeriod["7d"],
		report30d:       reportsByPeriod["30d"],
		refreshedAt:     time.Now(),
	}
	t.cold.Store(snap)
	t.coldLastSuccess.Store(snap.refreshedAt.Unix())

	t.logger.Info("cold tier refreshed",
		"tier", "cold",
		"periods", coldPeriods,
		"reports_total", len(reportsByPeriod),
	)
}

// warnMcpFailure logs a failed MCP call, rate-limited per tier and tool.
func (t *tieredRefresher) warnMcpFailure(tier, tool string, monitors int, err error, extra ...any) {
	logMcpFailure(t.logger, &t.mcpWarn, tier, tool, monitors, err, extra...)
}

func (t *tieredRefresher) callMcp(ctx context.Context, call func(ctx context.Context) error) error {
	return callMcpWithBackoff(ctx, t.logger, t.mcpBackoffBase, t.mcpBudget, t.apiQuota, call)
}

// currentMonitorUUIDs returns the monitor UUIDs from the most recently
// published HOT snapshot. Empty result means HOT has not run yet (cold-
// start race) or the project has zero monitors; callers must treat the
// empty case as "skip this fan-out and wait for the next tick".
//
// The accessor reads through a single atomic.Pointer.Load() and copies
// the slice so concurrent HOT publications cannot mutate the result the
// caller is iterating over.
func (t *tieredRefresher) currentMonitorUUIDs() []string {
	hot := t.hot.Load()
	if hot == nil || len(hot.monitors) == 0 {
		return nil
	}
	uuids := make([]string, 0, len(hot.monitors))
	for _, m := range hot.monitors {
		uuids = append(uuids, m.UUID)
	}
	return uuids
}

// filterUUIDMap returns a new map containing only the keys present in
// includedUUIDs. Used by the WARM tier to drop excluded monitors from the
// MCP-derived per-monitor maps. Generic on the value type so the same
// helper covers float64 / int alike.
func filterUUIDMap[V any](m map[string]V, includedUUIDs map[string]struct{}) map[string]V {
	if m == nil {
		return nil
	}
	out := make(map[string]V, len(m))
	for k, v := range m {
		if _, ok := includedUUIDs[k]; ok {
			out[k] = v
		}
	}
	return out
}

// fetchMcpDataForTier is the tiered-mode counterpart of
// Collector.fetchMcpData, with a tier label. It is a separate loop rather than
// a shared implementation on purpose: the two paths differ in MTTA handling
// (per-uuid entry here, aggregate in legacy), succeeded counting, seed source
// (WARM snapshot here, cache indexes in legacy), deadline-partial semantics and
// nil-client shape. mcp_fetch_parity_test.go pins each difference; read it
// before attempting to merge them. The tier label is plumbed into logs so
// operators can tell WARM-driven partials apart.
func (t *tieredRefresher) fetchMcpDataForTier(ctx context.Context, monitors []hyperping.Monitor, tier string) (mcpData, error) {
	if t.mcp == nil {
		return mcpData{
			responseTime: map[string]float64{},
			mtta:         map[string]float64{},
			anomalyCount: map[string]int{},
			anomalyScore: map[string]float64{},
		}, nil
	}

	// Seed result maps from the previous WARM snapshot so per-monitor
	// failures retain stale values rather than dropping the series. Similar
	// to Collector.fetchMcpData, but sourced from the per-tier snapshot
	// instead of the legacy cache.
	res := mcpData{
		responseTime: map[string]float64{},
		mtta:         map[string]float64{},
		anomalyCount: map[string]int{},
		anomalyScore: map[string]float64{},
	}
	if prev := t.warm.Load(); prev != nil {
		for k, v := range prev.responseTime {
			res.responseTime[k] = v
		}
		for k, v := range prev.mtta {
			res.mtta[k] = v
		}
		for k, v := range prev.anomalyCount {
			res.anomalyCount[k] = v
		}
		for k, v := range prev.anomalyScore {
			res.anomalyScore[k] = v
		}
		res.totalAlerts = prev.totalAlerts
	}

	n := len(monitors)
	run := newMcpCycle(ctx, t.mcpBudget, t.warmTTL)
	defer run.stop()

	// Paused monitors produce no new data: no anomaly calls for them.
	active := make([]hyperping.Monitor, 0, n)
	allUUIDs := make([]string, 0, n)
	for _, m := range monitors {
		allUUIDs = append(allUUIDs, m.UUID)
		if !m.Paused {
			active = append(active, m)
		}
	}
	activeUUIDs := make([]string, 0, len(active))
	for _, m := range active {
		activeUUIDs = append(activeUUIDs, m.UUID)
	}
	var fresh *MCPFreshness
	if t.mcpMetrics != nil {
		fresh = t.mcpMetrics.Freshness
	}
	fresh.track(tier, "response_time", allUUIDs)
	fresh.track(tier, "mtta", allUUIDs)
	fresh.track(tier, "anomalies", activeUUIDs)
	na := len(active)

	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)

	// Planned calls, cheapest coverage first: the global alerts call, then
	// response time and MTTA as list calls (one per batch of monitors),
	// then one anomalies call per monitor for as many monitors as the
	// cycle's budget share leaves room for.
	batches := chunkMonitorUUIDs(monitors, mcpUUIDBatchSize)
	anomalyN := na
	if share := t.mcpBudget.CycleShare(t.warmTTL); share >= 0 {
		anomalyN = min(na, max(0, share-1-2*len(batches)))
	}

	// Global alerts fetch.
	wg.Add(1)
	go func() {
		defer wg.Done()
		var alerts *hyperping.AlertHistory
		err := t.callMcp(run.ctx, func(opCtx context.Context) (callErr error) {
			alerts, callErr = t.mcp.ListRecentAlerts(opCtx)
			return callErr
		})
		if err != nil {
			if run.failed(err) {
				t.logger.Warn("mcp list_recent_alerts failed", "tier", tier, "error", err)
			}
			return
		}
		run.successes.Add(1)
		if alerts == nil {
			return
		}
		mu.Lock()
		res.totalAlerts = alerts.Total()
		mu.Unlock()
	}()

	// Response time and MTTA, batched. Each monitor's own entry is used;
	// a monitor missing from the reply keeps its previous value.
	var rtStale, mttaStale atomic.Int64
	if n > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			now := time.Now().UTC()
			from := now.Add(-24 * time.Hour)
			for _, uuids := range batches {
				var report *hyperping.MonitorResponseTimeResponse
				err := t.callMcp(run.ctx, func(opCtx context.Context) (callErr error) {
					report, callErr = t.mcp.GetMonitorResponseTime(opCtx, from, now, uuids...)
					return callErr
				})
				if err != nil {
					rtStale.Add(int64(len(uuids)))
					if run.failed(err) {
						t.warnMcpFailure(tier, "get_monitor_response_time", len(uuids), err)
					}
				} else {
					run.successes.Add(1)
					// A monitor missing from a successful reply (paused,
					// no data in 24h) keeps its value and is still current.
					fresh.mark(tier, "response_time", uuids...)
					if report != nil {
						want := uuidSet(uuids)
						mu.Lock()
						for _, e := range report.Monitors {
							if _, ok := want[e.UUID]; ok {
								res.responseTime[e.UUID] = e.AvgResponseTime
							}
						}
						mu.Unlock()
					}
				}

				// MTTA: only monitors with acknowledged alerts get an
				// entry; the project-wide aggregate is never used per
				// monitor (v1.8.2 fix, mirrors the cold tier).
				var mttaReport *hyperping.MonitorMttaResponse
				err = t.callMcp(run.ctx, func(opCtx context.Context) (callErr error) {
					mttaReport, callErr = t.mcp.GetMonitorMtta(opCtx, from, now, uuids...)
					return callErr
				})
				if err != nil {
					mttaStale.Add(int64(len(uuids)))
					if run.failed(err) {
						t.warnMcpFailure(tier, "get_monitor_mtta", len(uuids), err)
					}
					continue
				}
				run.successes.Add(1)
				// No entry means no acknowledged alerts: still current.
				fresh.mark(tier, "mtta", uuids...)
				if mttaReport != nil {
					want := uuidSet(uuids)
					mu.Lock()
					for _, e := range mttaReport.Monitors {
						if _, ok := want[e.UUID]; ok {
							res.mtta[e.UUID] = e.Mtta
						}
					}
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()

	// Anomalies: one call per monitor, starting where the previous cycle
	// stopped so a budget-limited project refreshes every monitor in turn.
	var anomalyOK atomic.Int64
	if anomalyN > 0 {
		type queued struct {
			pos  int
			uuid string
		}
		monitorChan := make(chan queued, anomalyN)
		start := t.anomalyCursor % na
		for i := 0; i < anomalyN; i++ {
			monitorChan <- queued{pos: i, uuid: active[(start+i)%na].UUID}
		}
		close(monitorChan)
		// sentAt[i]: the call for queue position i reached the server.
		sentAt := make([]atomic.Bool, anomalyN)

		for i := 0; i < min(mcpAnomalyWorkers, anomalyN); i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for q := range monitorChan {
					uuid := q.uuid
					if run.ctx.Err() != nil {
						// Rate-limit stop, cycle deadline or shutdown.
						if ctx.Err() == nil {
							run.deferred.Add(1)
						}
						continue
					}
					var anomalies []hyperping.MonitorAnomaly
					err := t.callMcp(run.ctx, func(opCtx context.Context) (callErr error) {
						anomalies, callErr = t.mcp.GetMonitorAnomalies(opCtx, uuid)
						return callErr
					})
					if err != nil {
						if run.sent(err) {
							sentAt[q.pos].Store(true)
						}
						if run.failed(err) {
							t.warnMcpFailure(tier, "get_monitor_anomalies", 1, err, "uuid", uuid)
						}
						continue
					}
					sentAt[q.pos].Store(true)
					anomalyOK.Add(1)
					run.successes.Add(1)
					maxScore := 0.0
					for _, a := range anomalies {
						if a.Score > maxScore {
							maxScore = a.Score
						}
					}
					mu.Lock()
					res.anomalyCount[uuid] = len(anomalies)
					res.anomalyScore[uuid] = maxScore
					mu.Unlock()
					fresh.mark(tier, "anomalies", uuid)
				}
			}()
		}
		wg.Wait()
		// The next cycle starts at the first queued monitor whose call did
		// not go out, so no monitor is skipped; a few may be fetched twice.
		next := anomalyN
		for i := range sentAt {
			if !sentAt[i].Load() {
				next = i
				break
			}
		}
		t.anomalyCursor = (start + next) % na
	}

	res.succeeded = int(run.successes.Load())
	if t.mcpMetrics != nil {
		t.mcpMetrics.MonitorsNotRefreshed.WithLabelValues(tier, "response_time").Set(float64(rtStale.Load()))
		t.mcpMetrics.MonitorsNotRefreshed.WithLabelValues(tier, "mtta").Set(float64(mttaStale.Load()))
		t.mcpMetrics.MonitorsNotRefreshed.WithLabelValues(tier, "anomalies").Set(float64(na - int(anomalyOK.Load())))
		t.mcpMetrics.CallsDeferredTotal.Add(float64(run.deferred.Load()))
	}
	if ok := int(anomalyOK.Load()); ok < na && ctx.Err() == nil {
		t.logger.Info("mcp anomalies refreshed for part of the monitors; the rest keep their previous value and are refreshed in turn",
			"tier", tier, "refreshed", ok, "monitors", na, "rate_limited", run.rateLimited.Load())
	}
	if run.failures.Load() > 0 {
		res.partial = true
		if t.mcpMetrics != nil {
			t.mcpMetrics.PartialRefreshTotal.Inc()
		}
	}
	return res, nil
}
