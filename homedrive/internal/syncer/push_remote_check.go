// push_remote_check.go guards the upload path against silently replacing a
// Drive edit that the pull side has not seen yet (issue #336). The Changes
// API is polled every 30 s and bisync runs hourly, so a Drive-side edit made
// just before a local edit would otherwise be overwritten by CopyFile with
// no .old.<N> copy and no conflict event (PLAN.md §11).
package syncer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// errPushConflictHandled is returned by checkRemoteBeforePush after the
// push was resolved as a conflict (loser kept as .old.<N>, journal, audit,
// MQTT and stats already done). handleEvent returns silently on it and the
// retry loop never retries it.
var errPushConflictHandled = errors.New("push resolved as conflict")

// checkRemoteBeforePush Stats the remote copy of rel before an upload and
// compares it with the journal baseline (remoteChangedSince: MD5 when both
// sides have one, else mtime within +-1s, like bisync and the puller).
//
//   - remote absent: nil, the caller uploads as before.
//   - remote unchanged since the baseline: nil.
//   - remote changed, or present with no baseline at all: unless the local
//     bytes equal the remote's (nothing to lose), the path is resolved as a
//     conflict and errPushConflictHandled is returned.
//   - Stat or journal read failure: a plain error, so the existing retry
//     loop tries again later; nothing is ever uploaded blind.
//
// Stat goes through RemoteFS.Stat, which skips Google-native documents
// (#331): a Google Doc sharing the name is "absent" here and the upload's
// own ErrGoogleDocument handling (#208) applies.
func (s *Syncer) checkRemoteBeforePush(ctx context.Context, rel string) error {
	localPath := filepath.Join(s.cfg.LocalRoot, filepath.FromSlash(rel))
	info, err := os.Stat(localPath)
	if err != nil {
		return nil // vanished or unreadable: the upload reports it as today
	}
	entry, exists, err := s.store.Get(ctx, rel)
	if err != nil {
		return fmt.Errorf("reading journal for %q before push: %w", rel, err)
	}
	remote, err := s.remote.Stat(ctx, rel)
	if err != nil {
		if errors.Is(err, ErrRemoteNotFound) {
			return nil
		}
		return fmt.Errorf("stat remote %q before push: %w", rel, err)
	}
	if exists && hasRemoteBaseline(entry) && !remoteChangedSince(entry, remote) {
		return nil
	}
	if remote.MD5 != "" {
		// Same bytes on both sides: not a conflict, whatever the mtimes say.
		if sum, err := fileMD5(localPath); err == nil && strings.EqualFold(sum, remote.MD5) {
			return nil
		}
	}
	return s.resolvePushConflict(ctx, rel, entry, remote, info.ModTime())
}

// hasRemoteBaseline reports whether the journal entry records what Drive
// held at the last sync (an MD5 or an mtime).
func hasRemoteBaseline(e JournalEntry) bool {
	return e.RemoteMD5 != "" || !e.RemoteMtime.IsZero()
}

// resolvePushConflict reuses the pull-side resolveConflict (newer wins, loser
// renamed to .old.<N> from the journal, conflict.detected/resolved events),
// then journals the winner so the watcher echo of the loser rename or of a
// remote-winner download is dropped by loop prevention and the next pull
// sees a matching baseline.
func (s *Syncer) resolvePushConflict(
	ctx context.Context,
	rel string,
	entry JournalEntry,
	remote RemoteObject,
	localMtime time.Time,
) error {
	start := s.nowFn()
	remote.Path = rel
	result, err := resolveConflict(ctx, conflictDeps{
		log:       s.logger,
		store:     s.store,
		remote:    s.remote,
		pub:       s.publisher,
		localRoot: s.cfg.LocalRoot,
		matcher:   s.cfg.Matcher,
		policy:    s.cfg.ConflictPolicy,
		dryRun:    s.cfg.DryRun,
		clock:     s.nowFn,
		retention: s.cfg.Retention,
		auditor:   s.cfg.Auditor,
	}, Change{Path: rel, Object: &remote}, entry, localMtime)
	if err != nil {
		return fmt.Errorf("resolving push conflict for %q: %w", rel, err)
	}

	final, origin := result.WinnerObject, "local"
	if result.Winner == "remote" {
		final, origin = remote, "remote"
	}
	record := s.pushEntry(rel, &final)
	record.LastOrigin = origin
	if err := s.store.Put(ctx, record); err != nil {
		s.logger.Error("store put failed after push conflict", "path", rel, "error", err.Error())
	}
	s.appendAudit(AuditEntry{
		Timestamp:  start,
		Op:         "conflict",
		Path:       rel,
		Origin:     "local",
		Resolution: result.Resolution,
		OldPath:    result.OldPath,
		DurationMs: s.nowFn().Sub(start).Milliseconds(),
	})
	emitOutcome(s.recorder, Outcome{Op: OutConflict, Path: rel, At: s.nowFn()})
	return errPushConflictHandled
}
