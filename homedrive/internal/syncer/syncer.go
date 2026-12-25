// Package syncer implements the push/pull sync engine with conflict
// resolution, exponential backoff retry, and bisync safety net.
//
// The Puller polls the Google Drive Changes API at a configurable
// interval, downloads remote modifications, runs conflict resolution
// when local and remote state diverge, and emits MQTT events and audit
// log entries for every operation.
//
// All external dependencies (RemoteFS, Store, Publisher) are expressed
// as local interfaces so the package compiles and tests in isolation.
package syncer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/oldsuffix"
)

// Config holds the push syncer configuration.
type Config struct {
	Workers   int         // Number of concurrent push workers (default 2).
	Retry     RetryConfig // Exponential backoff configuration.
	DryRun    bool        // If true, log intended actions without executing.
	LocalRoot string      // Root of the local sync directory.

	// ConflictPolicy, Matcher, Retention and Auditor drive the push-side
	// conflict resolution (issue #336), with the same meaning as the
	// PullerConfig fields. Zero values mean newer_wins and the default
	// ".old.<N>" format.
	ConflictPolicy ConflictPolicy
	Matcher        *oldsuffix.Matcher
	Retention      RetentionPolicy
	Auditor        *Auditor
}

// DefaultConfig returns a Config with PLAN.md defaults.
func DefaultConfig() Config {
	return Config{
		Workers: 2,
		Retry:   DefaultRetryConfig(),
	}
}

// Syncer is the push worker pool that processes watcher events.
type Syncer struct {
	cfg       Config
	remote    RemoteFS
	store     Store
	auditLog  AuditLogger
	publisher Publisher
	logger    *slog.Logger

	// deleteGuard suppresses echoes of homedrive's own local deletions
	// (issue #154); nil disables it.
	deleteGuard *DeleteGuard

	// bisyncMu coordinates push workers (RLock) with bisync (Lock).
	bisyncMu *sync.RWMutex

	// paths serialises work on one path with the Puller and bisync (#342).
	paths *PathLocks

	// sleepFn is injectable for testing; defaults to contextSleep.
	sleepFn func(context.Context, time.Duration)

	// nowFn is injectable for testing; defaults to time.Now.
	nowFn func() time.Time

	// recorder receives one Outcome per final push result; nil disables.
	recorder Recorder

	// links tracks the symlinks skipped by the push path and bisync
	// (issue #191); never nil after New.
	links *SymlinkTracker

	// rootGate, if set, vetoes push work while local_root is not the synced
	// tree (issue #170).
	rootGate RootGate

	// gdocSkips remembers the last reported state of each push skipped
	// because Drive holds a native Google document at that path (#208).
	gdocMu    sync.Mutex
	gdocSkips map[string]gdocPushState
}

// Option configures a Syncer.
type Option func(*Syncer)

// WithSleepFunc overrides the sleep function used by retry logic.
// Intended for tests to avoid real delays.
func WithSleepFunc(fn func(context.Context, time.Duration)) Option {
	return func(s *Syncer) { s.sleepFn = fn }
}

// WithNowFunc overrides the clock function. Intended for tests.
func WithNowFunc(fn func() time.Time) Option {
	return func(s *Syncer) { s.nowFn = fn }
}

// WithBisyncMutex sets the shared RWMutex for push/bisync coordination.
func WithBisyncMutex(mu *sync.RWMutex) Option {
	return func(s *Syncer) { s.bisyncMu = mu }
}

// WithPathLocks sets the per-path lock set shared with the Puller and
// bisync (issue #342). Without it the Syncer keeps a private set.
func WithPathLocks(l *PathLocks) Option {
	return func(s *Syncer) { s.paths = l }
}

// WithRecorder sets the statistics Recorder notified once per final push
// outcome (after retries).
func WithRecorder(r Recorder) Option {
	return func(s *Syncer) { s.recorder = r }
}

// New creates a push Syncer with the given dependencies.
func New(
	cfg Config,
	remote RemoteFS,
	store Store,
	auditLog AuditLogger,
	publisher Publisher,
	logger *slog.Logger,
	opts ...Option,
) *Syncer {
	if cfg.Workers < 1 {
		cfg.Workers = 2
	}
	if cfg.ConflictPolicy == "" {
		cfg.ConflictPolicy = PolicyNewerWins
	}
	if cfg.Matcher == nil {
		cfg.Matcher, _ = oldsuffix.New("") // never errors for the default format
	}
	s := &Syncer{
		cfg:       cfg,
		remote:    remote,
		store:     store,
		auditLog:  auditLog,
		publisher: publisher,
		logger:    logger,
		bisyncMu:  &sync.RWMutex{},
		paths:     NewPathLocks(),
		sleepFn:   contextSleep,
		nowFn:     time.Now,
	}
	s.links = NewSymlinkTracker(logger)
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Run starts the worker pool, consuming events and dirRenames from the
// provided channels. It blocks until ctx is cancelled. All workers are
// guaranteed to have stopped when Run returns.
func (s *Syncer) Run(
	ctx context.Context,
	events <-chan Event,
	dirRenames <-chan DirRename,
) {
	var wg sync.WaitGroup

	// Merge both channels into a single work channel.
	work := make(chan any, s.cfg.Workers*4)

	// Fan-in goroutine for events.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-events:
				if !ok {
					return
				}
				select {
				case work <- ev:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	// Fan-in goroutine for dir renames.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case dr, ok := <-dirRenames:
				if !ok {
					return
				}
				select {
				case work <- dr:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	// Start workers.
	var workerWg sync.WaitGroup
	for i := 0; i < s.cfg.Workers; i++ {
		workerWg.Add(1)
		go func(id int) {
			defer workerWg.Done()
			s.worker(ctx, id, work)
		}(i)
	}

	// Wait for context cancellation and fan-in goroutines to stop,
	// then close the work channel so workers drain and exit.
	wg.Wait()
	close(work)
	workerWg.Wait()
}

// worker processes items from the work channel until it is closed.
func (s *Syncer) worker(ctx context.Context, id int, work <-chan any) {
	s.logger.Info("push worker started", "worker_id", id)
	defer s.logger.Info("push worker stopped", "worker_id", id)

	for item := range work {
		if ctx.Err() != nil {
			return
		}
		switch v := item.(type) {
		case Event:
			s.handleEvent(ctx, v)
		case DirRename:
			s.handleDirRename(ctx, v)
		}
	}
}

// handleEvent processes a single file event with retry and coordination.
func (s *Syncer) handleEvent(ctx context.Context, ev Event) {
	start := s.nowFn()
	logger := s.logger.With("path", ev.Path, "op", ev.Op.String())

	if s.skipTrashEvent(ev) || s.skipExpectedDelete(logger, ev) || s.skipUnpairedRename(logger, ev) || s.skipSymlinkEvent(logger, ev) || s.skipDirEvent(logger, ev) {
		return
	}

	if s.cfg.DryRun {
		s.logDryRun(logger, ev)
		return
	}

	// Acquire read lock for push/bisync coordination.
	s.bisyncMu.RLock()
	defer s.bisyncMu.RUnlock()

	var obj *RemoteObject
	var rm removeOutcome
	// The path lock is taken per attempt (never across a backoff sleep) and,
	// after a successful attempt, kept until the journal write below (#342).
	var kept keptLock
	defer kept.Release()
	blocked, err := s.retryGated(ctx, logger, ev.Op.String(), func(ctx context.Context) error {
		return kept.attempt(s.paths, func() (execErr error) {
			if ev.Op == OpRemove {
				rm, execErr = s.execRemove(ctx, ev.Path)
				return execErr
			}
			obj, execErr = s.execEvent(ctx, ev)
			return execErr
		}, ev.Path)
	})
	if blocked {
		return // nothing was attempted: no journal change, no failure event
	}
	if errors.Is(err, errPushConflictHandled) {
		return // resolved, journaled and reported by resolvePushConflict
	}
	elapsed := s.nowFn().Sub(start)
	if errors.Is(err, ErrGoogleDocument) {
		s.skipGoogleDoc(logger, ev, err)
		return
	}
	if err == nil {
		s.clearGoogleDocSkip(ev.Path)
	}
	if ev.Op == OpRemove && s.recordDirRemove(ev.Path, rm, err, elapsed.Milliseconds()) {
		return
	}
	s.recordResult(ctx, ev.Path, ev.Op.String(), obj, err, elapsed)
}

// remoteDir returns the remote directory (relative to the remote root, ""
// for the root) that holds the root-relative file path rel.
func remoteDir(rel string) string {
	dir := filepath.ToSlash(filepath.Dir(filepath.FromSlash(rel)))
	if dir == "." {
		return ""
	}
	return dir
}

// execEvent dispatches a single event to the remote filesystem. For
// uploads it returns the resulting remote object so it can be journaled.
func (s *Syncer) execEvent(ctx context.Context, ev Event) (*RemoteObject, error) {
	switch ev.Op {
	case OpCreate, OpWrite:
		// ev.Path is relative to LocalRoot: upload the local file into
		// the matching remote directory.
		src := filepath.Join(s.cfg.LocalRoot, filepath.FromSlash(ev.Path))
		if err := s.checkRemoteBeforePush(ctx, ev.Path); err != nil {
			return nil, err
		}
		obj, err := s.remote.CopyFile(ctx, src, remoteDir(ev.Path))
		if err != nil {
			return nil, fmt.Errorf("copy file %q: %w", ev.Path, err)
		}
		return &obj, nil
	case OpRemove:
		_, err := s.execRemove(ctx, ev.Path)
		return nil, err
	default:
		return nil, fmt.Errorf("unhandled operation: %s", ev.Op)
	}
}

// appendAudit writes to the audit log, logging any write errors.
func (s *Syncer) appendAudit(entry AuditEntry) {
	if s.auditLog == nil {
		return
	}
	if err := s.auditLog.Log(entry); err != nil {
		s.logger.Error("audit log append failed", "error", err.Error())
	}
}

// publishEvent publishes an MQTT event, logging any publish errors.
func (s *Syncer) publishEvent(eventType string, payload map[string]any) {
	if s.publisher == nil {
		return
	}
	topic := s.publisher.Topic("events", eventType)
	if err := s.publisher.PublishJSON(topic, payload); err != nil {
		s.logger.Error("mqtt publish failed",
			"topic", topic,
			"error", err.Error(),
		)
	}
}

// contextSleep sleeps for the given duration, returning early if the
// context is cancelled.
func contextSleep(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
