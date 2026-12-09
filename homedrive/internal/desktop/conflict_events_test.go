package desktop

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/store"
)

// recEvents records published events (the syncer.Publisher method set).
type recEvents struct {
	mu   sync.Mutex
	got  []recEvent
	fail error
}

type recEvent struct {
	topic   string
	payload map[string]any
}

func (r *recEvents) Topic(parts ...string) string { return strings.Join(parts, "/") }

func (r *recEvents) PublishJSON(topic string, payload any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail != nil {
		return r.fail
	}
	r.got = append(r.got, recEvent{topic, payload.(map[string]any)})
	return nil
}

func (r *recEvents) topics() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, e := range r.got {
		out = append(out, e.topic)
	}
	return out
}

func TestGuard_Conflict_EventsOptional(t *testing.T) {
	t.Run("nil sinks", func(t *testing.T) {
		e := newGuardEnv(t)
		captureLog(t)
		now := time.Now()
		dst := e.dirtyEdit(t, "a.txt", "base", now)
		e.f.seed("a.txt", "remote edit", now.Add(-time.Hour))
		if _, err := e.copyThrough(dst, fakeSrc{remote: "a.txt", modTime: now, data: localEdit}); err != nil {
			t.Fatal(err)
		}
		if ff := e.f.byName("a.txt.old.1"); ff == nil {
			t.Error("no copy kept")
		}
	})
	t.Run("a failing publisher does not fail the resolution", func(t *testing.T) {
		r := newResolveEnv(t)
		r.ev.fail = errors.New("broker down")
		now := time.Now()
		dst, src := r.conflictAt(t, now.Add(-time.Hour), now)
		if _, err := r.copyThrough(dst, src); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(r.log.String(), "failed to publish conflict event") {
			t.Errorf("no WARN for the failed publish: %s", r.log)
		}
	})
}

func TestOpenConflictAudit_Append(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	for i := range 2 {
		au, f, err := openConflictAudit(dir, slog.Default())
		if err != nil {
			t.Fatal(err)
		}
		au.Log(store.AuditEntry{Op: "conflict", Path: "p", OldPath: "p.old.1", Resolution: "newer_wins:local"})
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, auditFileName))
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(string(b), "\n"); n != i+1 {
			t.Errorf("after open %d: %d lines, want %d (append)", i+1, n, i+1)
		}
	}
	st, err := os.Stat(filepath.Join(dir, auditFileName))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("audit log mode = %v, %v; want 0600", st, err)
	}
	if _, _, err := openConflictAudit(filepath.Join(dir, auditFileName, "x"), slog.Default()); err == nil {
		t.Error("a state dir below a file opened without error")
	}
}

func TestOpenAudit_Cases(t *testing.T) {
	t.Run("opens the log", func(t *testing.T) {
		g := NewGuardFs(t.Context(), newFakeDriveFs())
		c := g.openAudit(filepath.Join(t.TempDir(), "s"))
		if c == nil || g.conf.audit == nil {
			t.Fatal("audit not wired")
		}
		closeQuietly(c)
	})
	t.Run("empty state dir: no audit, no warning", func(t *testing.T) {
		buf := captureLog(t)
		g := NewGuardFs(t.Context(), newFakeDriveFs())
		if c := g.openAudit(""); c != nil || g.conf.audit != nil || buf.Len() != 0 {
			t.Errorf("closer %v, audit %v, log %q", c, g.conf.audit, buf)
		}
	})
	t.Run("unusable state dir: WARN and continue", func(t *testing.T) {
		buf := captureLog(t)
		file := filepath.Join(t.TempDir(), "f")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		g := NewGuardFs(t.Context(), newFakeDriveFs())
		if c := g.openAudit(filepath.Join(file, "x")); c != nil || g.conf.audit != nil {
			t.Errorf("closer %v, audit %v; want none", c, g.conf.audit)
		}
		if !strings.Contains(buf.String(), `"level":"WARN"`) || !strings.Contains(buf.String(), "audit log disabled") {
			t.Errorf("no WARN: %s", buf)
		}
	})
}

func TestClaim_Exhausted(t *testing.T) {
	var c conflictState
	if _, _, err := c.claim(defaultSuffix, "a.txt", func(string) bool { return true }); !errors.Is(err, errNoFreeOldName) {
		t.Errorf("claim = %v, want errNoFreeOldName", err)
	}
	if len(c.reserved) != 0 {
		t.Errorf("reserved %v after a failed claim", c.reserved)
	}
}
