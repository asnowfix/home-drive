// agent_control.go implements the httpctl.Deps interfaces (Pausable,
// Resyncable, Reloadable, StatusProvider, HealthChecker) so the HTTP
// control endpoint can query and control the running Agent. See
// PLAN.md §12 for the route table these back.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	httpctl "github.com/asnowfix/home-drive/homedrive/internal/http"

	"github.com/asnowfix/home-drive/homedrive/internal/config"
	"github.com/asnowfix/home-drive/homedrive/internal/rcloneclient"
	"github.com/asnowfix/home-drive/homedrive/internal/syncer"
	"github.com/asnowfix/home-drive/homedrive/pkg/homedrive"
)

// Pause stops the watcher pump from forwarding events to the push worker
// pool. Buffered events are dropped (and logged) rather than blocking the
// watcher, per the fsnotify non-blocking send design in internal/watcher.
// Pull and bisync are unaffected: PLAN.md §12 describes /pause as pausing
// "watcher + workers" (the push side), while pull is read-only and safe
// to keep running.
func (a *Agent) Pause(_ context.Context) error {
	a.paused.Store(true)
	a.log.Info("agent paused", "op", "pause")
	return nil
}

// Resume re-enables forwarding of watcher events to the push worker pool.
func (a *Agent) Resume(_ context.Context) error {
	a.paused.Store(false)
	a.log.Info("agent resumed", "op", "resume")
	return nil
}

// ForceResync triggers an immediate bisync pass, bypassing the hourly
// ticker. Returns syncer.ErrBisyncRunning if one is already in progress.
func (a *Agent) ForceResync(ctx context.Context) error {
	return mapRootBlocked(a.bisync.ForceRun(ctx))
}

// mapRootBlocked turns the syncer's root-guard refusal into the HTTP layer's.
func mapRootBlocked(err error) error {
	if errors.Is(err, syncer.ErrRootBlocked) {
		return fmt.Errorf("%w: %w", httpctl.ErrLocalRootBlocked, err)
	}
	return err
}

// AllowNextDeletes arms the one-shot override of the bisync mass-deletion
// guard (issue #156). Backs POST /bisync/allow-deletes and
// `homedrive ctl allow-deletes`.
func (a *Agent) AllowNextDeletes(_ context.Context) error {
	if a.bisync == nil {
		return errors.New("bisync not running")
	}
	if err := a.bisync.AllowNextDeletes(); err != nil {
		if errors.Is(err, syncer.ErrNoDeleteBlock) {
			return httpctl.ErrNothingBlocked
		}
		return err
	}
	return nil
}

// bisyncDeleteBlock maps the guard's current block onto the /status shape.
func (a *Agent) bisyncDeleteBlock() *httpctl.DeleteBlock {
	if a.bisync == nil {
		return nil
	}
	blk := a.bisync.DeleteBlock()
	if blk == nil {
		return nil
	}
	return &httpctl.DeleteBlock{
		Planned:   blk.Planned,
		Threshold: blk.Threshold,
		Reason:    blk.Reason,
		Since:     blk.Since.UTC().Format(time.RFC3339),
	}
}

// RunChainRepair runs the one-time nested .old.<N> chain repair pass
// (PLAN.md §11.5, issue #65 §3) on demand, independent of the automatic
// first-pass-after-upgrade run. Backs POST /conflict/repair and
// `homedrive ctl conflict repair`.
func (a *Agent) RunChainRepair(ctx context.Context, dryRun bool) (httpctl.RepairReport, error) {
	report, err := a.bisync.RunChainRepair(ctx, dryRun)
	if err != nil {
		return httpctl.RepairReport{}, mapRootBlocked(err)
	}

	links := make([]httpctl.RepairedLink, 0, len(report.Links))
	for _, l := range report.Links {
		links = append(links, httpctl.RepairedLink{OldPath: l.OldPath, NewPath: l.NewPath, Side: l.Side})
	}
	return httpctl.RepairReport{
		Scanned:  report.Scanned,
		Repaired: len(report.Links),
		Links:    links,
		DryRun:   dryRun,
	}, nil
}

// Reload re-reads the configuration file. Only the log level and the
// dry_run flag reported by /status are applied live; local_root, remote,
// watcher.exclude, push.workers, retry settings, and other structural
// settings require a full restart because they are baked into already
// -constructed components (watcher, syncer, puller, bisync) by design --
// re-wiring those live is out of scope for this issue (see PLAN.md §12,
// "Hot reload via SIGHUP or POST /reload").
func (a *Agent) Reload(_ context.Context) error {
	newCfg, err := config.Load(a.configPath)
	if err != nil {
		return fmt.Errorf("reload config: %w", err)
	}

	if a.logLevel != nil {
		a.logLevel.Set(parseLogLevel(newCfg.Logging.Level))
	}
	a.reloadedDryRun.Store(newCfg.DryRun)
	if a.statePub != nil {
		a.statePub.PublishOnce() // dry_run may have changed
	}

	a.log.Info("config reloaded",
		"op", "reload",
		"config", a.configPath,
		"log_level", newCfg.Logging.Level,
		"dry_run", newCfg.DryRun,
	)
	a.log.Warn("reload applies log level and status-reported dry_run only; " +
		"local_root, remote, watcher excludes, symlinks.copy_resolved_links, " +
		"push workers, and retry settings require a full restart to take effect")
	return nil
}

// Status reports the agent's current state for GET /status.
func (a *Agent) Status(ctx context.Context) (httpctl.StatusInfo, error) {
	state := "running"
	if a.paused.Load() {
		state = "paused"
	}

	snap := a.stats.Snapshot(time.Now())
	c24 := snap.Counts[homedrive.Window24h]
	rootBlock := a.localRootBlock()
	if rootBlock != nil {
		state = "root_blocked"
	} else if a.quotaBlocked() {
		state = homedrive.StateQuotaBlocked
	}

	return httpctl.StatusInfo{
		State:         state,
		Version:       a.version,
		PendingUp:     len(a.pushEvents) + len(a.pushRenames),
		PendingDown:   0, // pull applies each Changes API page synchronously; no queue to report
		LastPush:      timeToRFC3339(snap.LastPush),
		LastPull:      timeToRFC3339(snap.LastPull),
		QuotaUsedPct:  a.quotaUsedPct(ctx),
		Conflicts24h:  int(c24.Conflicts),
		BytesUp24h:    c24.BytesUp,
		BytesDown24h:  c24.BytesDown,
		DryRun:        a.reloadedDryRun.Load(),
		UptimeSeconds: int64(time.Since(a.startTime).Seconds()),
		Throughput:    snap.Throughput,

		BisyncDeleteBlocked: a.bisyncDeleteBlock(),
		LocalRootBlocked:    rootBlock,
		SkippedSymlinks:     a.skippedSymlinks(),
		CopyResolvedLinks:   a.copyResolvedLinks(),

		CopyResolvedLinksCount: len(a.copyResolvedLinks()),
		DriveSymlinks:          a.driveLinks().Paths,
		DriveSymlinksCount:     a.driveLinks().Count,
		DriveSymlinksTruncated: a.driveLinks().Truncated,
	}, nil
}

// localRootBlock maps the root guard's current block onto the /status shape.
func (a *Agent) localRootBlock() *httpctl.RootBlock {
	blk := a.rootGuard.Block()
	if blk == nil {
		return nil
	}
	return &httpctl.RootBlock{
		Reason: blk.Reason,
		Detail: blk.Detail,
		Since:  blk.Since.UTC().Format(time.RFC3339),
	}
}

// quotaUsedPct performs a live quota lookup for /status. Errors are
// swallowed (returning 0) since quota is best-effort display data, not a
// health signal in its own right.
func (a *Agent) quotaUsedPct(ctx context.Context) int {
	q, err := a.rfs.Quota(ctx)
	if err != nil || q.Total <= 0 {
		return 0
	}
	return int(float64(q.Used) / float64(q.Total) * 100)
}

// Healthz aggregates health from the store, rclone remote, and (if
// enabled) MQTT for GET /healthz.
func (a *Agent) Healthz(_ context.Context) (httpctl.HealthResult, error) {
	components := []httpctl.ComponentHealth{a.storeHealth(), a.rcloneHealth()}
	if a.mqttReal != nil {
		components = append(components, a.mqttHealth())
	}

	healthy := true
	for _, c := range components {
		if !c.Healthy {
			healthy = false
		}
	}
	return httpctl.HealthResult{Healthy: healthy, Components: components}, nil
}

func (a *Agent) storeHealth() httpctl.ComponentHealth {
	if _, err := a.journal.Count(); err != nil {
		return httpctl.ComponentHealth{Name: "store", Healthy: false, Message: err.Error()}
	}
	return httpctl.ComponentHealth{Name: "store", Healthy: true}
}

// oauthStatusReporter is implemented by rcloneclient.RcloneFS (an
// optional capability, not part of the RemoteFS interface -- see
// homedrive-test-mocks: MemFS/FlakyFS need not implement it). Declared
// here, at the point of use, rather than added to RemoteFS, since
// rcloneHealth is the only caller.
type oauthStatusReporter interface {
	OAuthStatus() rcloneclient.OAuthStatus
}

// rcloneHealth reports whether the remote filesystem was initialized. It
// deliberately does not make a live Drive API call on every /healthz poll
// to avoid burning API quota on a monitoring endpoint.
//
// It does surface the last-observed Drive Changes API OAuth
// client_id/client_secret precondition (issue #67) as Degraded, without
// flipping Healthy to false: push and the hourly bisync safety net
// (PLAN.md §7.2) are unaffected by this condition, only incremental pull
// is, and it clears only via an operator reconfiguring OAuth credentials
// and restarting -- not via whatever action a monitoring system would
// take on an unhealthy /healthz (e.g. an automatic restart), which could
// not fix it and could make the operator-visibility problem worse by
// masking it behind restart-loop noise instead. See RcloneFS.OAuthStatus
// for why this reads cached state and costs no extra Drive API quota.
func (a *Agent) rcloneHealth() httpctl.ComponentHealth {
	if a.rfs == nil {
		return httpctl.ComponentHealth{Name: "rclone", Healthy: false, Message: "not initialized"}
	}

	health := httpctl.ComponentHealth{
		Name:    "rclone",
		Healthy: true,
		Message: "initialized; no live probe (avoids Drive API quota use on health checks)",
	}

	if reporter, ok := a.rfs.(oauthStatusReporter); ok {
		if status := reporter.OAuthStatus(); status.Checked && !status.ClientConfigured {
			health.Degraded = true
			health.Message = "oauth client_id/client_secret not configured for remote; " +
				"Drive Changes API polling is failing and backing off (push and the " +
				"hourly bisync safety net are unaffected) -- see homedrive/README.md " +
				"prerequisites"
		}
	}
	return health
}

func (a *Agent) mqttHealth() httpctl.ComponentHealth {
	if a.mqttReal.Connected() {
		return httpctl.ComponentHealth{Name: "mqtt", Healthy: true}
	}
	return httpctl.ComponentHealth{Name: "mqtt", Healthy: false, Message: "disconnected"}
}

// timeToRFC3339 renders t as an RFC3339 UTC string, or "" for the zero
// time so the JSON field is omitted.
func timeToRFC3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// parseLogLevel maps a config log level string to a slog.Level, defaulting
// to Info for unrecognized values.
func parseLogLevel(level string) slog.Level {
	switch level {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// driveLinks is the held symlink set of the last bisync pass (#191), zero
// when nothing is held.
func (a *Agent) driveLinks() syncer.DriveLinks {
	if a.symlinks == nil {
		return syncer.DriveLinks{}
	}
	return a.symlinks.DriveLinks()
}

// copyResolvedLinks is the effective symlinks.copy_resolved_links list
// (issue #191): what this host applies, nil by default.
func (a *Agent) copyResolvedLinks() []string {
	if a.cfg == nil {
		return nil
	}
	return a.cfg.Symlinks.CopyResolvedLinks
}

// skippedSymlinks is the number of symlinks skipped as never synced (#191).
func (a *Agent) skippedSymlinks() int {
	if a.symlinks == nil {
		return 0
	}
	return a.symlinks.Count()
}
