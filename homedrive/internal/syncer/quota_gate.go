package syncer

import (
	"errors"
	"sync"
	"sync/atomic"

	"github.com/asnowfix/home-drive/homedrive/internal/rcloneclient"
)

// ErrQuotaExhausted is the same sentinel as rcloneclient.ErrQuotaExhausted
// (see ErrGone for why no adapter is used): Drive refused an upload because
// the account is out of storage (HTTP 403 storageQuotaExceeded). Retrying
// cannot help until space is freed, so retryFunc returns it at once.
var ErrQuotaExhausted = rcloneclient.ErrQuotaExhausted

// ErrPushPaused is returned inside the push path while the QuotaGate is
// paused. Like ErrRootBlocked it ends the retry loop and the work is dropped
// with no remote call and no journal change; bisync pushes it once the
// pause lifts (PLAN.md §14 Phase 10).
var ErrPushPaused = errors.New("push paused: Drive quota exhausted")

// QuotaGate pauses and resumes uploads for quota throttling. It satisfies
// quota.PushController (PausePush/ResumePush); the push syncer and bisync
// consult PushPaused before every upload. Pull is never gated. Safe for
// concurrent use; the zero value is an unpaused gate.
type QuotaGate struct {
	paused atomic.Bool

	mu          sync.Mutex
	onExhausted func()
}

// PausePush pauses uploads.
func (g *QuotaGate) PausePush() { g.paused.Store(true) }

// ResumePush resumes uploads.
func (g *QuotaGate) ResumePush() { g.paused.Store(false) }

// PushPaused reports whether uploads are paused. A nil gate never pauses.
func (g *QuotaGate) PushPaused() bool { return g != nil && g.paused.Load() }

// OnExhausted registers fn, called once each time an upload refused for
// quota pauses a running gate (the quota monitor's NoteExhausted).
func (g *QuotaGate) OnExhausted(fn func()) {
	g.mu.Lock()
	g.onExhausted = fn
	g.mu.Unlock()
}

// ReportExhausted pauses uploads after Drive refused one for lack of
// storage, and notifies the OnExhausted hook on the first report of a pause.
func (g *QuotaGate) ReportExhausted() {
	if g == nil || g.paused.Swap(true) {
		return
	}
	g.mu.Lock()
	fn := g.onExhausted
	g.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// WithQuotaGate makes the push syncer skip uploads while gate is paused and
// pause it when an upload fails with ErrQuotaExhausted.
func WithQuotaGate(gate *QuotaGate) Option {
	return func(s *Syncer) { s.quotaGate = gate }
}

// SetQuotaGate makes bisync leave uploads (local-only, local-changed and
// conflict entries) for a later pass while gate is paused; downloads and
// deletions continue. Call before the first pass.
func (b *Bisync) SetQuotaGate(gate *QuotaGate) { b.quotaGate = gate }

// skipUploadForQuota reports whether d is left for a later pass because
// uploads are paused. Nothing is journaled, so the next pass re-detects it.
func (b *Bisync) skipUploadForQuota(d FileDiff) bool {
	switch d.Kind {
	case DiffLocalOnly, DiffLocalChanged, DiffConflict:
	default:
		return false
	}
	if !b.quotaGate.PushPaused() {
		return false
	}
	b.log.Debug("bisync upload skipped: Drive quota exhausted", "path", d.Path, "op", "quota_skip")
	return true
}

// noteQuotaErr pauses uploads when err is Drive refusing one for quota.
func (b *Bisync) noteQuotaErr(err error) {
	if errors.Is(err, ErrQuotaExhausted) {
		b.log.Warn("Drive refused an upload: storage quota exhausted, pausing pushes", "op", "quota_exhausted")
		b.quotaGate.ReportExhausted()
	}
}
