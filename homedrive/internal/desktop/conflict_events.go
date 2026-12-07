package desktop

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/oldsuffix"
	"github.com/asnowfix/home-drive/homedrive/internal/store"
)

// auditFileName is the desktop audit log, below the state directory.
const auditFileName = "audit.jsonl"

// Resolution strings, as NAS mode writes them (syncer/conflict.go and
// conflict_delete.go).
const (
	resolutionLocal   = "newer_wins:local"
	resolutionRemote  = "newer_wins:remote"
	resolutionKeepMod = "delete_vs_modify:keep_modified"
)

// conflictEvents has the method set of syncer.Publisher, so the MQTT
// publisher of phase D5 (#180) plugs in unchanged. Desktop mode wires nil
// until then: events are then not published, only logged and audited.
type conflictEvents interface {
	PublishJSON(topic string, payload any) error
	Topic(parts ...string) string
}

// conflictState is what conflict resolution needs besides the remote: where
// events and audit lines go, a clock, and the names reserved by resolutions
// in flight (design 6.6). The sinks are set once, before the mount starts.
type conflictState struct {
	events conflictEvents
	audit  *store.Auditor
	now    func() time.Time

	mu       sync.Mutex
	reserved map[string]struct{}
}

// setConflictSinks sets where conflict events and audit lines go; either may
// be nil. It must be called before the guard serves uploads.
func (g *GuardFs) setConflictSinks(ev conflictEvents, au *store.Auditor) {
	g.conf.events, g.conf.audit = ev, au
}

func (g *GuardFs) clock() time.Time {
	if g.conf.now != nil {
		return g.conf.now()
	}
	return time.Now()
}

// publish sends a conflict event with NAS mode's payload shape: ts (RFC 3339,
// UTC) and type are added here. A failure is logged, never returned.
func (g *GuardFs) publish(typ string, payload map[string]any) {
	ev := g.conf.events
	if ev == nil {
		return
	}
	payload["ts"] = g.clock().UTC().Format(time.RFC3339)
	payload["type"] = typ
	if err := ev.PublishJSON(ev.Topic("events", typ), payload); err != nil {
		slog.Warn("failed to publish conflict event", "op", "conflict", "type", typ, "path", payload["path"], "error", err)
	}
}

func (g *GuardFs) publishDetected(path string, local, remote time.Time) {
	g.publish("conflict.detected", map[string]any{
		"path":         path,
		"local_mtime":  local.UTC().Format(time.RFC3339),
		"remote_mtime": remote.UTC().Format(time.RFC3339),
	})
}

func (g *GuardFs) publishResolved(path, resolution, oldPath string) {
	g.publish("conflict.resolved", map[string]any{"path": path, "resolution": resolution, "kept_old_as": oldPath})
}

// auditConflict appends the audit line of a resolved conflict.
func (g *GuardFs) auditConflict(path, resolution, oldPath string) {
	if g.conf.audit != nil {
		g.conf.audit.Log(store.AuditEntry{Op: "conflict", Path: path, Resolution: resolution, OldPath: oldPath})
	}
}

// auditConflictError appends the audit line of a conflict that could not be
// resolved (nothing was overwritten).
func (g *GuardFs) auditConflictError(path string, err error) {
	if g.conf.audit != nil {
		g.conf.audit.LogError("conflict", path, err)
	}
}

// claim picks the oldest free .old.<N> name of p (oldsuffix.NextOldN) and
// reserves it, atomically with respect to other claims, so two resolutions in
// flight never choose the same name. inUse reports names taken on Drive or in
// the cache. The returned func releases the reservation.
func (c *conflictState) claim(m *oldsuffix.Matcher, p string, inUse func(string) bool) (string, func(), error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reserved == nil {
		c.reserved = map[string]struct{}{}
	}
	taken := func(name string) bool {
		_, held := c.reserved[name]
		return held || inUse(name)
	}
	base, n := oldsuffix.NextOldN(m, p, taken)
	name := m.Format(base, n)
	if taken(name) { // NextOldN gave up at its cap
		return "", nil, fmt.Errorf("%w for %s", errNoFreeOldName, p)
	}
	c.reserved[name] = struct{}{}
	return name, func() {
		c.mu.Lock()
		delete(c.reserved, name)
		c.mu.Unlock()
	}, nil
}

// openConflictAudit opens <stateDir>/audit.jsonl (0600, append) and returns
// the auditor and the file to close at shutdown.
func openConflictAudit(stateDir string, log *slog.Logger) (*store.Auditor, io.Closer, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("desktop: create state dir: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(stateDir, auditFileName), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // state dir from the config
	if err != nil {
		return nil, nil, fmt.Errorf("desktop: open audit log: %w", err)
	}
	return store.NewAuditor(f, log), f, nil
}

// openAudit points the guard's audit lines at <stateDir>/audit.jsonl. A log
// that cannot be opened costs the audit trail, not the mount: it is reported
// at WARN and the result is nil.
func (g *GuardFs) openAudit(stateDir string) io.Closer {
	if stateDir == "" {
		return nil
	}
	au, f, err := openConflictAudit(stateDir, slog.Default())
	if err != nil {
		slog.Warn("conflict audit log disabled", "op", "conflict", "error", err)
		return nil
	}
	g.setConflictSinks(g.conf.events, au)
	return f
}

// closeQuietly closes c when it is set; a close error of an append-only log
// has nowhere useful to go.
func closeQuietly(c io.Closer) {
	if c != nil {
		_ = c.Close()
	}
}
