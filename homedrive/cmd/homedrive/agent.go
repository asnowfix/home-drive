// agent.go wires the full homedrive sync engine per PLAN.md §3.2: watcher,
// push syncer, pull (Changes API), bisync safety net, MQTT publisher, and
// HTTP control endpoint, all sharing one BoltDB journal and one bisync
// coordination mutex.
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	httpctl "github.com/asnowfix/home-drive/homedrive/internal/http"

	"github.com/asnowfix/home-drive/homedrive/internal/config"
	"github.com/asnowfix/home-drive/homedrive/internal/mqtt"
	"github.com/asnowfix/home-drive/homedrive/internal/oldsuffix"
	"github.com/asnowfix/home-drive/homedrive/internal/rcloneclient"
	"github.com/asnowfix/home-drive/homedrive/internal/stats"
	"github.com/asnowfix/home-drive/homedrive/internal/store"
	"github.com/asnowfix/home-drive/homedrive/internal/syncer"
	"github.com/asnowfix/home-drive/homedrive/internal/trash"
	"github.com/asnowfix/home-drive/homedrive/internal/watcher"
)

// Agent owns every long-running component of the homedrive sync engine
// and implements the httpctl.Deps interfaces so the HTTP control endpoint
// can query and control it.
type Agent struct {
	cfg        *config.Config
	configPath string
	version    string
	log        *slog.Logger
	logLevel   *slog.LevelVar // nil in tests that don't need live level changes

	journal   *store.Journal
	auditFile *os.File // nil if audit logging is disabled

	// oldSuffixMatcher is compiled once from cfg.Conflict.OldSuffixFormat
	// and shared (same pointer) across every component that names or
	// parses conflict-loser paths, so their collapsing decisions
	// (oldsuffix.NextOldN) always agree. See PLAN.md §11.2/§11.5.
	oldSuffixMatcher *oldsuffix.Matcher

	rfs rcloneclient.RemoteFS

	mqttReal *mqtt.Client // non-nil only when MQTT is enabled and connected

	// rootGuard pauses pull, push and bisync while local_root is missing or
	// is not the tree being synced (issue #170).
	rootGuard *syncer.RootGuard
	// rootResumed is set when the guard passes again after a block; cancelRun
	// (set by Run) then stops the agent, which returns ErrRootResumed.
	rootResumed atomic.Bool
	cancelRun   context.CancelFunc

	watch      *watcher.Watcher
	pushSyncer *syncer.Syncer
	puller     *syncer.Puller
	bisync     *syncer.Bisync

	// trasher performs every local deletion made by sync (freedesktop.org
	// trash, issue #155) and purges the entries it trashed.
	trasher *trash.Trasher

	// deleteGuard wraps trasher and records each local deletion so the push
	// syncer does not echo it back to Drive (issue #154).
	deleteGuard *syncer.DeleteGuard

	// symlinks tracks symlinks skipped by push and bisync (issue #191),
	// shared by both so a path is reported once.
	symlinks *syncer.SymlinkTracker

	// bisyncMu is shared between the push syncer (RLock), the pull loop
	// (RLock, taken by this package around each PollOnce call since
	// syncer.Puller does not itself coordinate with bisync), and bisync
	// (Lock). See PLAN.md §7.2.
	bisyncMu *sync.RWMutex

	// pathLocks serialises one path across push, pull and bisync (#342).
	// Lock order: bisyncMu, then path locks.
	pathLocks *syncer.PathLocks

	httpSrv *httpctl.Server

	// pushEvents/pushRenames are the channels between the watcher pump
	// and the push syncer worker pool.
	pushEvents  chan syncer.Event
	pushRenames chan syncer.DirRename

	paused         atomic.Bool
	reloadedDryRun atomic.Bool
	startTime      time.Time

	// stats backs both GET /status and the status v2 MQTT document;
	// statePub is nil when MQTT is disabled (status_v2.go).
	stats    *stats.Tracker
	statePub *mqtt.StatePublisher
	quota    quotaCache
}

// AgentOpts groups the inputs needed to build an Agent, kept separate from
// Agent itself so tests can construct partially-wired agents directly.
type AgentOpts struct {
	ConfigPath string
	DryRun     bool
	Version    string
	Log        *slog.Logger
	LogLevel   *slog.LevelVar
}

// newAgent loads configuration and constructs every component of the sync
// engine, wiring them together per PLAN.md §3.2. It does not start any
// goroutines; call Run to do that.
func newAgent(ctx context.Context, opts AgentOpts) (*Agent, error) {
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}

	cfg, err := config.Load(opts.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	if opts.DryRun {
		cfg.DryRun = true
	}

	journal, err := openState(cfg, log)
	if err != nil {
		return nil, err
	}

	auditAdapter, auditor, rawAudit, auditFile, err := buildAuditLog(cfg, log)
	if err != nil {
		_ = journal.Close()
		return nil, err
	}

	rfs, err := rcloneclient.NewRcloneFS(ctx, rcloneclient.RcloneFSConfig{
		Remote:     cfg.Remote,
		ConfigPath: cfg.RcloneConfig,
		Exclude:    cfg.Watcher.Exclude,
		IDResolver: journal,
		Log:        log,
	})
	if err != nil {
		_ = journal.Close()
		closeAuditFile(auditFile, log)
		return nil, fmt.Errorf("init rclone remote: %w", err)
	}

	pub, mqttReal, err := buildPublisher(cfg, log)
	if err != nil {
		_ = journal.Close()
		closeAuditFile(auditFile, log)
		return nil, err
	}

	// config.Load already validated cfg.Conflict.OldSuffixFormat, so this
	// cannot actually fail here; treat a failure as an internal
	// invariant violation rather than silently falling back.
	matcher, err := oldsuffix.New(cfg.Conflict.OldSuffixFormat)
	if err != nil {
		_ = journal.Close()
		closeAuditFile(auditFile, log)
		return nil, fmt.Errorf("compile old-suffix matcher: %w", err)
	}

	a := &Agent{
		cfg:              cfg,
		configPath:       opts.ConfigPath,
		version:          opts.Version,
		log:              log,
		logLevel:         opts.LogLevel,
		journal:          journal,
		auditFile:        auditFile,
		oldSuffixMatcher: matcher,
		rfs:              rfs,
		mqttReal:         mqttReal,
		bisyncMu:         &sync.RWMutex{},
		pathLocks:        syncer.NewPathLocks(),
		pushEvents:       make(chan syncer.Event, cfg.Push.Workers*4+4),
		pushRenames:      make(chan syncer.DirRename, cfg.Push.Workers*4+4),
	}
	a.reloadedDryRun.Store(cfg.DryRun)

	a.buildStats()
	a.rootGuard = a.newRootGuard(journal, auditor, pub)

	a.trasher = newTrasher(cfg, journal, auditor, log)
	a.buildDeleteGuard()

	if err := a.buildWatcher(); err != nil {
		a.closeResources()
		return nil, err
	}
	a.buildPushSyncer(pub, auditAdapter, auditor)
	a.buildPuller(pub, auditAdapter, auditor)
	a.buildBisync(pub, rawAudit, auditor)
	if err := a.buildHTTPServer(); err != nil {
		a.closeResources()
		return nil, err
	}

	return a, nil
}

// newTrasher builds the freedesktop.org trash used for every local deletion
// made by sync, and for purging the entries it trashed (issue #155).
func newTrasher(cfg *config.Config, j *store.Journal, auditor *store.Auditor, log *slog.Logger) *trash.Trasher {
	return trash.New(trash.Config{
		PurgeAge:  cfg.Trash.PurgeAfterOrDefault(),
		DryRun:    cfg.DryRun,
		LocalRoot: cfg.LocalRoot,
		Records:   j,
		Audit:     auditor,
		Log:       log,
	})
}

// buildAuditLog opens the JSONL audit log file (if configured) and returns
// the syncer.AuditLogger adapter, the raw io.Writer for bisync, and the
// underlying *os.File so it can be closed on shutdown.
func buildAuditLog(cfg *config.Config, log *slog.Logger) (syncer.AuditLogger, *store.Auditor, io.Writer, *os.File, error) {
	if cfg.State.AuditLog == "" {
		return nil, nil, nil, nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(cfg.State.AuditLog), 0o755); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("create audit log dir: %w", err)
	}
	f, err := os.OpenFile(cfg.State.AuditLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o640)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("open audit log: %w", err)
	}
	auditor := store.NewAuditor(f, log)
	adapter := &auditLoggerAdapter{a: auditor}
	return adapter, auditor, f, f, nil
}

func closeAuditFile(f *os.File, log *slog.Logger) {
	if f == nil {
		return
	}
	if err := f.Close(); err != nil {
		log.Error("audit file close error", "error", err)
	}
}

// buildPublisher constructs a real MQTT publisher when cfg.MQTT.Enabled is
// true, or a no-op publisher otherwise. This is the fix for the gap
// described in issue #49: production previously always used noopPublisher.
// A broker that is unreachable at start is not an error (issue #185): the
// client keeps retrying in the background.
func buildPublisher(cfg *config.Config, log *slog.Logger) (syncer.Publisher, *mqtt.Client, error) {
	if !cfg.MQTT.Enabled {
		return noopPublisher{}, nil, nil
	}

	host, username := hostAndUser()
	client, err := mqtt.New(mqtt.Config{
		Broker:            cfg.MQTT.Broker,
		ClientIDPrefix:    cfg.MQTT.ClientIDPrefix,
		BaseTopic:         cfg.MQTT.BaseTopic,
		HADiscoveryPrefix: cfg.MQTT.HADiscoveryPrefix,
		QoS:               cfg.MQTT.QoS,
	}, host, username, log)
	if err != nil {
		return nil, nil, fmt.Errorf("connect mqtt: %w", err)
	}
	return client, client, nil
}

// hostAndUser returns the local hostname and OS username used to build
// unique MQTT client IDs and topic paths.
func hostAndUser() (string, string) {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown-host"
	}
	name := "unknown-user"
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	return host, name
}

// buildWatcher constructs the fsnotify watcher feeding the push job queue.
func (a *Agent) buildWatcher() error {
	wcfg := watcher.Config{
		LocalRoot:           a.cfg.LocalRoot,
		Debounce:            a.cfg.Watcher.Debounce.Duration,
		DirRenamePairWindow: a.cfg.Watcher.DirRenamePairWindow.Duration,
		Exclude:             a.cfg.Watcher.Exclude,
	}
	w, err := watcher.New(wcfg, &watcherStoreAdapter{j: a.journal, root: a.cfg.LocalRoot}, a.log)
	if err != nil {
		return fmt.Errorf("init watcher: %w", err)
	}
	a.watch = w
	return nil
}

// buildPushSyncer constructs the push worker pool per cfg.Push.
func (a *Agent) buildPushSyncer(pub syncer.Publisher, audit syncer.AuditLogger, auditor *store.Auditor) {
	pushCfg := syncer.Config{
		Workers: a.cfg.Push.Workers,
		Retry: syncer.RetryConfig{
			MaxAttempts:    a.cfg.Push.Retry.MaxAttempts,
			InitialBackoff: a.cfg.Push.Retry.InitialBackoff.Duration,
			MaxBackoff:     a.cfg.Push.Retry.MaxBackoff.Duration,
		},
		DryRun:    a.cfg.DryRun,
		LocalRoot: a.cfg.LocalRoot,

		ConflictPolicy: syncer.ConflictPolicy(a.cfg.Conflict.Policy),
		Matcher:        a.oldSuffixMatcher,
		Retention:      retentionPolicy(a.cfg.Conflict.Retention),
		Auditor:        auditor,
	}
	js := store.NewJournalStore(a.journal, a.log)
	js.Matcher = a.oldSuffixMatcher
	a.pushSyncer = syncer.New(
		pushCfg,
		a.rfs,
		js,
		audit,
		pub,
		a.log,
		syncer.WithBisyncMutex(a.bisyncMu),
		syncer.WithPathLocks(a.pathLocks),
		syncer.WithRecorder(a.stats),
		syncer.WithRootGate(a.rootGuard),
		syncer.WithDeleteGuard(a.deleteGuard),
		syncer.WithSymlinkTracker(a.symlinkTracker()),
	)
}

// buildPuller constructs the Drive Changes API poller per cfg.Pull.
func (a *Agent) buildPuller(pub syncer.Publisher, audit syncer.AuditLogger, auditor *store.Auditor) {
	interval := a.cfg.Pull.ChangesAPIInterval.Duration
	if interval <= 0 {
		interval = 30 * time.Second
	}
	js := store.NewJournalStore(a.journal, a.log)
	js.Matcher = a.oldSuffixMatcher
	a.puller = syncer.NewPuller(
		syncer.PullerConfig{
			Interval:       interval,
			LocalRoot:      a.cfg.LocalRoot,
			ConflictPolicy: syncer.ConflictPolicy(a.cfg.Conflict.Policy),
			Matcher:        a.oldSuffixMatcher,
			Retention:      retentionPolicy(a.cfg.Conflict.Retention),
			Auditor:        auditor,
			Exclude:        a.cfg.Watcher.Exclude,
			Remover:        a.localRemover(),
			Gate:           a.rootGuard,
			DryRun:         a.cfg.DryRun,
			Recorder:       a.stats,
			PathLocks:      a.pathLocks,
		},
		a.rfs,
		js,
		audit,
		pub,
		a.log,
		time.Now,
	)
}

// buildBisync constructs the hourly bisync safety net per cfg.Pull.BisyncInterval,
// sharing bisyncMu with the push syncer and the pull loop.
func (a *Agent) buildBisync(pub syncer.Publisher, rawAudit io.Writer, auditor *store.Auditor) {
	interval := a.cfg.Pull.BisyncInterval.Duration
	if interval <= 0 {
		interval = time.Hour
	}
	b, _ := syncer.NewBisync(syncer.BisyncOpts{
		Config: syncer.BisyncConfig{
			Interval:      interval,
			LocalRoot:     a.cfg.LocalRoot,
			DryRun:        a.cfg.DryRun,
			Matcher:       a.oldSuffixMatcher,
			Retention:     retentionPolicy(a.cfg.Conflict.Retention),
			SweepInterval: a.cfg.Conflict.Retention.SweepInterval.Duration,
			RepairChains:  a.cfg.Conflict.RepairChains == nil || *a.cfg.Conflict.RepairChains,
			Exclude:       a.cfg.Watcher.Exclude,

			MaxDeleteCount: derefInt(a.cfg.Bisync.MaxDeleteCount),
			MaxDeletePct:   derefInt(a.cfg.Bisync.MaxDeletePct),
			Remover:        a.localRemover(),
		},
		Links:     a.symlinkTracker(),
		Remote:    a.rfs,
		Journal:   &bisyncJournalAdapter{j: a.journal},
		MQTT:      pub,
		Audit:     rawAudit,
		Logger:    a.log,
		Mu:        a.bisyncMu,
		PathLocks: a.pathLocks,
		Auditor:   auditor,
		Gate:      a.rootGuard,
		Recorder:  a.stats,
	})
	a.bisync = b
}

// derefInt returns *p, or 0 (meaning "use the default") for nil.
func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// retentionPolicy converts config.RetentionCfg (YAML-facing) to
// syncer.RetentionPolicy (the type PruneOldSiblings/SweepOldFiles consume).
func retentionPolicy(cfg config.RetentionCfg) syncer.RetentionPolicy {
	return syncer.RetentionPolicy{
		MaxPerFile: cfg.MaxPerFile,
		MaxAge:     cfg.MaxAge.Duration,
	}
}

// buildHTTPServer constructs the HTTP control endpoint per cfg.HTTP. It
// fails if cfg.HTTP.Listen is bound to a non-loopback address without
// cfg.HTTP.AuthToken set (see httpctl.ErrAuthTokenRequired).
func (a *Agent) buildHTTPServer() error {
	srv, err := httpctl.NewServer(
		httpctl.ServerConfig{
			ListenAddr:    a.cfg.HTTP.Listen,
			EnableMetrics: a.cfg.HTTP.Metrics,
			AuthToken:     a.cfg.HTTP.AuthToken,
		},
		httpctl.Deps{
			Pausable:        a,
			Resyncable:      a,
			DeleteOverrider: a,
			Reloadable:      a,
			StatusProvider:  a,
			HealthChecker:   a,
			ChainRepairer:   a,
		},
		nil,
		a.log,
	)
	if err != nil {
		return fmt.Errorf("build http server: %w", err)
	}
	a.httpSrv = srv
	return nil
}

// closeResources releases everything opened during construction. Used when
// newAgent fails partway through.
func (a *Agent) closeResources() {
	if a.journal != nil {
		_ = a.journal.Close()
	}
	closeAuditFile(a.auditFile, a.log)
}

// buildDeleteGuard wraps the trasher so the push syncer can recognise (and
// not echo) the deletions sync makes locally (issue #154). No trasher, no
// guard: sync then refuses to delete anything.
func (a *Agent) buildDeleteGuard() {
	if a.trasher == nil {
		return
	}
	a.deleteGuard = syncer.NewDeleteGuard(a.cfg.LocalRoot, a.trasher,
		syncer.DefaultDeleteGuardTTL, time.Now)
}

// localRemover returns the remover for sync's local deletions: the trash
// wrapped by the delete guard. It is a true nil interface when the agent has
// no trasher, so removeLocalPath refuses to delete (ErrNoRemover).
func (a *Agent) localRemover() syncer.LocalRemover {
	if a.deleteGuard == nil {
		return nil
	}
	return a.deleteGuard
}

// symlinkTracker returns the agent's shared skipped-symlink tracker,
// creating it on first use.
func (a *Agent) symlinkTracker() *syncer.SymlinkTracker {
	if a.symlinks == nil {
		a.symlinks = syncer.NewSymlinkTracker(a.log)
		a.symlinks.SetPolicy(syncer.NewLinkPolicy(a.copyResolvedLinks()))
	}
	return a.symlinks
}
