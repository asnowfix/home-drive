package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/config"
	httpctl "github.com/asnowfix/home-drive/homedrive/internal/http"
	"github.com/asnowfix/home-drive/homedrive/internal/rcloneclient"
	"github.com/asnowfix/home-drive/homedrive/internal/stats"
	"github.com/asnowfix/home-drive/homedrive/internal/syncer"
)

func TestAgent_PauseResume_TogglesState(t *testing.T) {
	a := &Agent{log: slog.Default()}

	if a.paused.Load() {
		t.Fatal("expected agent to start unpaused")
	}
	if err := a.Pause(context.Background()); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if !a.paused.Load() {
		t.Error("expected paused=true after Pause")
	}
	if err := a.Resume(context.Background()); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if a.paused.Load() {
		t.Error("expected paused=false after Resume")
	}
}

func newBisyncTestAgent(t *testing.T) *Agent {
	t.Helper()
	j := newTestJournal(t)
	b, _ := syncer.NewBisync(syncer.BisyncOpts{
		Config:  syncer.BisyncConfig{LocalRoot: t.TempDir(), Interval: time.Hour},
		Remote:  newFakeRemoteFS(),
		Journal: &bisyncJournalAdapter{j: j},
		Logger:  slog.Default(),
	})
	return &Agent{log: slog.Default(), bisync: b}
}

func TestAgent_ForceResync_SucceedsOnce(t *testing.T) {
	a := newBisyncTestAgent(t)

	if err := a.ForceResync(context.Background()); err != nil {
		t.Fatalf("first ForceResync: %v", err)
	}
	// The bisync run loop is not started, so the forceCh buffer (size 1)
	// stays full: a second immediate trigger must report "already running".
	if err := a.ForceResync(context.Background()); err == nil {
		t.Error("expected the second ForceResync to report bisync already running")
	}
}

func TestAgent_AllowNextDeletes_AndStatusBlock(t *testing.T) {
	a := newBisyncTestAgent(t)

	// Nothing is blocked, so the override is refused (the endpoint answers 409).
	if err := a.AllowNextDeletes(context.Background()); !errors.Is(err, httpctl.ErrNothingBlocked) {
		t.Fatalf("AllowNextDeletes = %v, want httpctl.ErrNothingBlocked", err)
	}
	if blk := a.bisyncDeleteBlock(); blk != nil {
		t.Errorf("block = %+v, want nil before any blocked run", blk)
	}
	// An agent without bisync cannot arm the override, and never panics.
	bare := &Agent{log: slog.Default()}
	if err := bare.AllowNextDeletes(context.Background()); err == nil {
		t.Error("expected an error arming the override without bisync")
	}
	if blk := bare.bisyncDeleteBlock(); blk != nil {
		t.Errorf("block = %+v, want nil without bisync", blk)
	}
}

func TestAgent_Reload_AppliesLogLevelAndDryRun(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	yaml := "logging:\n  level: debug\ndry_run: true\n"
	if err := os.WriteFile(configPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	logLevel := &slog.LevelVar{}
	logLevel.Set(slog.LevelInfo)
	a := &Agent{log: slog.Default(), configPath: configPath, logLevel: logLevel}

	if err := a.Reload(context.Background()); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if logLevel.Level() != slog.LevelDebug {
		t.Errorf("expected log level debug, got %v", logLevel.Level())
	}
	if !a.reloadedDryRun.Load() {
		t.Error("expected dry_run=true after reload")
	}
}

func TestAgent_Reload_MissingConfig_ReturnsError(t *testing.T) {
	a := &Agent{log: slog.Default(), configPath: "/nonexistent/config.yaml"}

	if err := a.Reload(context.Background()); err == nil {
		t.Fatal("expected an error reloading a missing config file")
	}
}

func TestAgent_Status_ReportsRealState(t *testing.T) {
	remote := newFakeRemoteFS()
	remote.quota = rcloneclient.Quota{Used: 50, Total: 200}

	a := &Agent{
		log:         slog.Default(),
		version:     "test-version",
		rfs:         remote,
		pushEvents:  make(chan syncer.Event, 4),
		pushRenames: make(chan syncer.DirRename, 4),
		startTime:   time.Now().Add(-10 * time.Second),
		stats:       stats.New(stats.Config{}),
	}
	a.reloadedDryRun.Store(true)
	a.pushEvents <- syncer.Event{Path: "x"}

	info, err := a.Status(context.Background())
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if info.State != "running" {
		t.Errorf("expected state=running, got %s", info.State)
	}
	if info.Version != "test-version" {
		t.Errorf("expected version=test-version, got %s", info.Version)
	}
	if info.PendingUp != 1 {
		t.Errorf("expected pending_up=1, got %d", info.PendingUp)
	}
	if info.QuotaUsedPct != 25 {
		t.Errorf("expected quota_used_pct=25, got %d", info.QuotaUsedPct)
	}
	if !info.DryRun {
		t.Error("expected dry_run=true")
	}
	if info.UptimeSeconds < 1 {
		t.Errorf("expected uptime_seconds >= 1, got %d", info.UptimeSeconds)
	}

	a.paused.Store(true)
	info, err = a.Status(context.Background())
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if info.State != "paused" {
		t.Errorf("expected state=paused, got %s", info.State)
	}
}

func TestAgent_Healthz_AggregatesComponents(t *testing.T) {
	j := newTestJournal(t)
	a := &Agent{log: slog.Default(), journal: j, rfs: newFakeRemoteFS()}

	result, err := a.Healthz(context.Background())
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	if !result.Healthy {
		t.Errorf("expected overall healthy=true, got components %+v", result.Components)
	}
	if len(result.Components) != 2 {
		t.Errorf("expected 2 components (store, rclone) with mqtt disabled, got %d", len(result.Components))
	}
}

func TestAgent_Healthz_UnhealthyWhenRcloneNotInitialized(t *testing.T) {
	j := newTestJournal(t)
	a := &Agent{log: slog.Default(), journal: j, rfs: nil}

	result, err := a.Healthz(context.Background())
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	if result.Healthy {
		t.Error("expected overall healthy=false when rfs is not initialized")
	}
}

func TestAgent_Healthz_UnhealthyWhenStoreClosed(t *testing.T) {
	j := newTestJournal(t)
	_ = j.Close() // force Count() to fail
	a := &Agent{log: slog.Default(), journal: j, rfs: newFakeRemoteFS()}

	result, err := a.Healthz(context.Background())
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	if result.Healthy {
		t.Error("expected overall healthy=false when the store is closed")
	}
}

// TestAgent_RcloneHealth_DegradedWhenOAuthClientMissing proves issue #67's
// chosen healthz shape: a missing client_id/client_secret is surfaced as
// Degraded on the rclone component, WITHOUT flipping Healthy to false or
// the overall /healthz result unhealthy -- see rcloneHealth's doc comment
// for why (avoiding a restart-loop response to a condition only an
// operator, not a restart, can fix).
func TestAgent_RcloneHealth_DegradedWhenOAuthClientMissing(t *testing.T) {
	j := newTestJournal(t)
	rfs := &fakeRemoteFSWithOAuthStatus{
		fakeRemoteFS: newFakeRemoteFS(),
		status:       rcloneclient.OAuthStatus{Checked: true, ClientConfigured: false},
	}
	a := &Agent{log: slog.Default(), journal: j, rfs: rfs}

	health := a.rcloneHealth()
	if !health.Healthy {
		t.Errorf("expected rclone component to stay Healthy=true, got %+v", health)
	}
	if !health.Degraded {
		t.Errorf("expected rclone component Degraded=true when oauth client is not configured, got %+v", health)
	}
	if health.Message == "" {
		t.Error("expected a non-empty degraded message")
	}

	result, err := a.Healthz(context.Background())
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	if !result.Healthy {
		t.Errorf("expected overall healthy=true even when rclone is degraded, got components %+v", result.Components)
	}
}

// TestAgent_RcloneHealth_NotDegradedWhenOAuthClientConfigured is the
// negative case: ClientConfigured=true must never report Degraded, even
// though Checked=true.
func TestAgent_RcloneHealth_NotDegradedWhenOAuthClientConfigured(t *testing.T) {
	j := newTestJournal(t)
	rfs := &fakeRemoteFSWithOAuthStatus{
		fakeRemoteFS: newFakeRemoteFS(),
		status:       rcloneclient.OAuthStatus{Checked: true, ClientConfigured: true},
	}
	a := &Agent{log: slog.Default(), journal: j, rfs: rfs}

	health := a.rcloneHealth()
	if health.Degraded {
		t.Errorf("expected Degraded=false when oauth client is configured, got %+v", health)
	}
}

// TestAgent_RcloneHealth_NotDegradedBeforeFirstCheck proves an unchecked
// status (Checked=false, e.g. before the first pull cycle completes) is
// not misreported as degraded -- "not yet known" must not read as "known
// broken".
func TestAgent_RcloneHealth_NotDegradedBeforeFirstCheck(t *testing.T) {
	j := newTestJournal(t)
	rfs := &fakeRemoteFSWithOAuthStatus{
		fakeRemoteFS: newFakeRemoteFS(),
		status:       rcloneclient.OAuthStatus{Checked: false, ClientConfigured: false},
	}
	a := &Agent{log: slog.Default(), journal: j, rfs: rfs}

	health := a.rcloneHealth()
	if health.Degraded {
		t.Errorf("expected Degraded=false before the first OAuth check, got %+v", health)
	}
}

// TestAgent_RcloneHealth_NoOAuthStatusCapability proves rcloneHealth
// degrades gracefully (literally: stays non-degraded) for a RemoteFS that
// does not implement the optional oauthStatusReporter capability at all
// -- the common case for every mock in this test suite, and for MemFS in
// syncer tests.
func TestAgent_RcloneHealth_NoOAuthStatusCapability(t *testing.T) {
	j := newTestJournal(t)
	a := &Agent{log: slog.Default(), journal: j, rfs: newFakeRemoteFS()}

	health := a.rcloneHealth()
	if !health.Healthy || health.Degraded {
		t.Errorf("expected Healthy=true Degraded=false without the capability, got %+v", health)
	}
}

func TestTimeToRFC3339_ZeroIsEmpty(t *testing.T) {
	if got := timeToRFC3339(time.Time{}); got != "" {
		t.Errorf("expected empty string for zero time, got %q", got)
	}
	got := timeToRFC3339(time.Date(2026, 11, 15, 12, 0, 0, 0, time.FixedZone("CET", 3600)))
	if got != "2026-11-15T11:00:00Z" {
		t.Errorf("got %q, want UTC Z form", got)
	}
}

// TestAgent_Status_Reports24hCounters is the regression test for bug (a):
// bytes_*_24h and conflicts_24h were hard-coded to 0.
func TestAgent_Status_Reports24hCounters(t *testing.T) {
	now := time.Now()
	tr := stats.New(stats.Config{})
	tr.Record(syncer.Outcome{Op: syncer.OutPull, Dir: syncer.DirDown, Bytes: 20 << 20, At: now})
	tr.Record(syncer.Outcome{Op: syncer.OutPush, Dir: syncer.DirUp, Bytes: 7, At: now})
	tr.Record(syncer.Outcome{Op: syncer.OutConflict, At: now})

	a := &Agent{log: slog.Default(), rfs: newFakeRemoteFS(), stats: tr, startTime: now}
	info, err := a.Status(context.Background())
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if info.BytesDown24h != 20<<20 || info.BytesUp24h != 7 || info.Conflicts24h != 1 {
		t.Errorf("24h counters = down %d up %d conflicts %d", info.BytesDown24h, info.BytesUp24h, info.Conflicts24h)
	}
	if info.LastPull == "" || info.LastPush == "" {
		t.Errorf("last_pull/last_push should come from the tracker: %+v", info)
	}
	if len(info.Throughput) != 5 || info.Throughput["24h"].BytesDown != 20<<20 || info.Throughput["1m"].FilesUp != 1 {
		t.Errorf("throughput = %+v", info.Throughput)
	}
}

func TestParseLogLevel_Cases(t *testing.T) {
	cases := map[string]slog.Level{
		"debug": slog.LevelDebug,
		"warn":  slog.LevelWarn,
		"error": slog.LevelError,
		"info":  slog.LevelInfo,
		"":      slog.LevelInfo,
		"bogus": slog.LevelInfo,
	}
	for in, want := range cases {
		if got := parseLogLevel(in); got != want {
			t.Errorf("parseLogLevel(%q) = %v, want %v", in, got, want)
		}
	}
}

// Ensure sync.RWMutex zero value doesn't panic when Agent is constructed
// without bisyncMu explicitly set in a test (guards against future field
// additions breaking these lightweight test constructions).
var _ = sync.RWMutex{}

// issue #191: /status carries the number of skipped symlinks.
func TestAgent_Status_SkippedSymlinks(t *testing.T) {
	tr := syncer.NewSymlinkTracker(slog.New(slog.DiscardHandler))
	a := &Agent{log: slog.Default(), rfs: newFakeRemoteFS(), stats: stats.New(stats.Config{}), symlinks: tr}

	info, err := a.Status(context.Background())
	if err != nil || info.SkippedSymlinks != 0 {
		t.Fatalf("no links: info.SkippedSymlinks=%d err=%v, want 0", info.SkippedSymlinks, err)
	}
	b, _ := json.Marshal(info)
	if strings.Contains(string(b), "skipped_symlinks") {
		t.Errorf("zero count must be omitted: %s", b)
	}

	tr.Report("a", syncer.LinkUnresolved, "tgt")
	tr.Report("b", syncer.LinkOutsideRoot, "tgt")
	info, _ = a.Status(context.Background())
	if info.SkippedSymlinks != 2 {
		t.Errorf("SkippedSymlinks = %d, want 2", info.SkippedSymlinks)
	}
	b, _ = json.Marshal(info)
	if !strings.Contains(string(b), `"skipped_symlinks":2`) {
		t.Errorf("status JSON lacks skipped_symlinks: %s", b)
	}
}

// issue #191: /status lists the effective symlinks.copy_resolved_links
// patterns and their count; both are absent with the default empty list.
func TestAgent_Status_CopyResolvedLinks(t *testing.T) {
	tests := []struct {
		name     string
		patterns []string
		wantKeys bool
	}{
		{"DefaultEmpty", nil, false},
		{"TwoPatterns", []string{"Brain/.claude/skills/**", "Brain/shared/**"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{Symlinks: config.SymlinksConfig{CopyResolvedLinks: tt.patterns}}
			a := &Agent{log: slog.Default(), cfg: cfg, rfs: newFakeRemoteFS(), stats: stats.New(stats.Config{})}

			info, err := a.Status(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			b, _ := json.Marshal(info)
			if got := strings.Contains(string(b), "copy_resolved_links"); got != tt.wantKeys {
				t.Fatalf("copy_resolved_links present = %v, want %v: %s", got, tt.wantKeys, b)
			}
			if info.CopyResolvedLinksCount != len(tt.patterns) || len(info.CopyResolvedLinks) != len(tt.patterns) {
				t.Errorf("count=%d list=%v, want %v", info.CopyResolvedLinksCount, info.CopyResolvedLinks, tt.patterns)
			}
			for i, p := range tt.patterns {
				if info.CopyResolvedLinks[i] != p {
					t.Errorf("pattern %d = %q, want %q", i, info.CopyResolvedLinks[i], p)
				}
			}
			if tt.wantKeys && !strings.Contains(string(b), `"copy_resolved_links_count":2`) {
				t.Errorf("status JSON lacks the count: %s", b)
			}
		})
	}
}

// issue #191: /status lists the symlink entries held for Drive (capped, with
// the cut-off count); the count is always present and 0 by default.
func TestAgent_Status_DriveSymlinks(t *testing.T) {
	tr := syncer.NewSymlinkTracker(slog.New(slog.DiscardHandler))
	a := &Agent{log: slog.Default(), rfs: newFakeRemoteFS(), stats: stats.New(stats.Config{}), symlinks: tr}

	info, err := a.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(info)
	if !strings.Contains(string(b), `"drive_symlinks_count":0`) || strings.Contains(string(b), `"drive_symlinks":`) {
		t.Errorf("default: want count 0 and no list: %s", b)
	}

	tr.SetDriveLinks(syncer.DriveLinks{Count: 53, Paths: []string{"a/l1", "a/l2", "a/l3"}, Truncated: 50})
	info, _ = a.Status(context.Background())
	b, _ = json.Marshal(info)
	for _, want := range []string{`"drive_symlinks":["a/l1","a/l2","a/l3"]`, `"drive_symlinks_count":53`, `"drive_symlinks_truncated":50`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("status lacks %s: %s", want, b)
		}
	}
}
