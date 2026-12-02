package syncer

import (
	"log/slog"
	"os"
	"path/filepath"
)

// maxGdocSkips bounds the push-skip memory (one small entry per path) so a
// tree full of colliding names cannot grow it without limit on a Pi.
const maxGdocSkips = 1024

// gdocPushState is the local file state a skip was last reported for. A
// change of mtime or size is a new situation and is reported again.
type gdocPushState struct {
	modTime int64 // local UnixNano
	size    int64 // local bytes
}

// skipGoogleDoc handles a push refused because Drive holds a native Google
// document at that path (issue #208). It is a conflict-type skip, not a
// failure: nothing is journaled, no push.failure is published, the error is
// not recorded as a push outcome and the Drive object is never touched. The
// skip is reported (WARN, audit, conflict outcome) once per local
// (path, mtime, size); repeats are logged at DEBUG only.
func (s *Syncer) skipGoogleDoc(logger *slog.Logger, ev Event, err error) {
	state := s.localGdocState(ev.Path)
	if !s.firstGdocSighting(ev.Path, state) {
		logger.Debug("push still skipped (Google document)", "origin", "local")
		return
	}
	logger.Warn("push skipped: Drive object is a native Google document",
		"origin", "local",
		"hint", "homedrive never converts or overwrites a Google document; "+
			"rename the local file or the Drive document to sync both",
		"error", err)
	s.appendAudit(AuditEntry{
		Timestamp:  s.nowFn(),
		Op:         "conflict",
		Path:       ev.Path,
		Resolution: "skipped:google_document",
	})
	emitOutcome(s.recorder, Outcome{Op: OutConflict, Path: ev.Path, At: s.nowFn()})
}

// localGdocState stats the local file; a vanished file yields the zero state.
func (s *Syncer) localGdocState(rel string) gdocPushState {
	fi, err := os.Stat(filepath.Join(s.cfg.LocalRoot, filepath.FromSlash(rel)))
	if err != nil {
		return gdocPushState{}
	}
	return gdocPushState{modTime: fi.ModTime().UnixNano(), size: fi.Size()}
}

// firstGdocSighting reports whether state differs from what was last
// reported for path, and remembers it.
func (s *Syncer) firstGdocSighting(path string, state gdocPushState) bool {
	s.gdocMu.Lock()
	defer s.gdocMu.Unlock()
	if prev, ok := s.gdocSkips[path]; ok && prev == state {
		return false
	}
	if s.gdocSkips == nil || len(s.gdocSkips) >= maxGdocSkips {
		s.gdocSkips = make(map[string]gdocPushState)
	}
	s.gdocSkips[path] = state
	return true
}

// clearGoogleDocSkip forgets path once it pushes normally again (the
// conflict is resolved), so the memory holds only live skips.
func (s *Syncer) clearGoogleDocSkip(path string) {
	s.gdocMu.Lock()
	delete(s.gdocSkips, path)
	s.gdocMu.Unlock()
}
