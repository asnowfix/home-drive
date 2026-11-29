// Package http provides the loopback HTTP control endpoint for homedrive,
// serving /status, /pause, /resume, /resync, /reload, /healthz, and /metrics.
package http

import (
	"context"
	"errors"

	"github.com/asnowfix/home-drive/homedrive/pkg/homedrive"
)

// StatusInfo holds the current agent state returned by GET /status.
type StatusInfo struct {
	State         string `json:"state"`
	Version       string `json:"version"`
	PendingUp     int    `json:"pending_up"`
	PendingDown   int    `json:"pending_down"`
	LastPush      string `json:"last_push,omitempty"`
	LastPull      string `json:"last_pull,omitempty"`
	QuotaUsedPct  int    `json:"quota_used_pct"`
	Conflicts24h  int    `json:"conflicts_24h"`
	BytesUp24h    int64  `json:"bytes_up_24h"`
	BytesDown24h  int64  `json:"bytes_down_24h"`
	DryRun        bool   `json:"dry_run"`
	UptimeSeconds int64  `json:"uptime_seconds"`

	// Throughput holds the sliding windows 1m, 5m, 1h, 24h and 7d with
	// bytes, files and average rates (status-v2.md §5.3, schema 2.2). The
	// same type as the MQTT status document.
	Throughput map[string]homedrive.Throughput `json:"throughput"`

	// BisyncDeleteBlocked is set while the bisync mass-deletion guard is
	// vetoing the deletions of the last run that planned any (issue #156).
	// Under status v2 (#144) it maps to bisync.delete_blocked.
	BisyncDeleteBlocked *DeleteBlock `json:"bisync_delete_blocked,omitempty"`

	// LocalRootBlocked is set while pulls, pushes and bisync are paused
	// because local_root is missing or is not the synced tree (issue #170);
	// State is then "root_blocked".
	LocalRootBlocked *RootBlock `json:"local_root_blocked,omitempty"`

	// SkippedSymlinks is the number of symlinks in local_root skipped
	// because they are never synced (issue #191); omitted when zero. Under
	// status v2 it maps to guards.skipped_symlinks.
	SkippedSymlinks int `json:"skipped_symlinks,omitempty"`

	// CopyResolvedLinks is the effective symlinks.copy_resolved_links list
	// (machine-local opt-in, issue #191) and CopyResolvedLinksCount its
	// length; both omitted when the list is empty (the default).
	CopyResolvedLinks      []string `json:"copy_resolved_links,omitempty"`
	CopyResolvedLinksCount int      `json:"copy_resolved_links_count,omitempty"`

	// DriveSymlinks lists (first 50, sorted) the symlink entries homedrive
	// holds in its synced state for Drive: journal entries at or under a
	// symlink of the local tree, as of the last bisync pass. The count is
	// always present and expected to be 0; DriveSymlinksTruncated says how
	// many names were cut off. Never read by following a link.
	DriveSymlinks          []string `json:"drive_symlinks,omitempty"`
	DriveSymlinksCount     int      `json:"drive_symlinks_count"`
	DriveSymlinksTruncated int      `json:"drive_symlinks_truncated,omitempty"`
}

// RootBlock says why local_root is not being synced.
type RootBlock struct {
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
	Since  string `json:"since"`
}

// DeleteBlock describes deletions vetoed by the bisync mass-deletion guard.
type DeleteBlock struct {
	Planned   int    `json:"planned"`
	Threshold int    `json:"threshold"`
	Reason    string `json:"reason"`
	Since     string `json:"since"`
}

// ErrLocalRootBlocked is returned by Resyncable and ChainRepairer while
// local_root is not the synced tree (issue #170); the endpoints answer 503.
var ErrLocalRootBlocked = errors.New("local_root is not the synced tree: sync is paused")

// ErrNothingBlocked is returned by DeleteOverrider.AllowNextDeletes when no
// bisync deletions are blocked; the endpoint answers 409.
var ErrNothingBlocked = errors.New("no bisync deletions are blocked, nothing to allow")

// DeleteOverrider is implemented by the syncer to arm the one-shot override
// of the bisync mass-deletion guard: the next bisync run's deletions go
// through once, then the override resets.
type DeleteOverrider interface {
	AllowNextDeletes(ctx context.Context) error
}

// ComponentHealth reports the health of a single subsystem.
type ComponentHealth struct {
	Name    string `json:"name"`
	Healthy bool   `json:"healthy"`
	Message string `json:"message,omitempty"`

	// Degraded flags a known, non-fatal problem with this component --
	// e.g. the rclone component's Drive Changes API OAuth client is
	// unconfigured (issue #67) -- that does not itself flip Healthy to
	// false. Kept separate from Healthy deliberately: some degraded
	// conditions only clear via operator action (not a restart), so
	// reporting them as unhealthy risks tripping external
	// monitoring/restart loops for a condition a restart cannot fix.
	Degraded bool `json:"degraded,omitempty"`
}

// HealthResult aggregates health from all checked components.
type HealthResult struct {
	Healthy    bool              `json:"healthy"`
	Components []ComponentHealth `json:"components"`
}

// Pausable is implemented by components that can be paused and resumed
// (e.g., the watcher and push workers).
type Pausable interface {
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
}

// Resyncable is implemented by the syncer to trigger an immediate bisync.
type Resyncable interface {
	ForceResync(ctx context.Context) error
}

// Reloadable is implemented by the config loader to hot-reload configuration.
type Reloadable interface {
	Reload(ctx context.Context) error
}

// ChainRepairer is implemented by the syncer to run the one-time nested
// .old.<N> chain repair pass (PLAN.md §11.5) on demand, independent of the
// automatic first-pass-after-upgrade run.
type ChainRepairer interface {
	RunChainRepair(ctx context.Context, dryRun bool) (RepairReport, error)
}

// RepairedLink describes one nested .old.<N> chain link renumbered onto
// its base's flat namespace by a chain repair pass.
type RepairedLink struct {
	OldPath string `json:"old_path"`
	NewPath string `json:"new_path"`
	Side    string `json:"side"`
}

// RepairReport summarizes one chain repair pass, returned by
// POST /conflict/repair.
type RepairReport struct {
	Scanned  int            `json:"scanned"`
	Repaired int            `json:"repaired"`
	Links    []RepairedLink `json:"links,omitempty"`
	DryRun   bool           `json:"dry_run"`
}

// StatusProvider returns the current agent status.
type StatusProvider interface {
	Status(ctx context.Context) (StatusInfo, error)
}

// HealthChecker returns the health of all monitored components.
type HealthChecker interface {
	Healthz(ctx context.Context) (HealthResult, error)
}
