package desktop

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestGuard_MoveSnapshotsBase: renaming a dirty file keeps the base it
// started from, because rclone recomputes the item's fingerprint from the
// object Move returns, which already carries a remote change (design 6.3).
func TestGuard_MoveSnapshotsBase(t *testing.T) {
	tests := []struct {
		name     string
		dirty    bool
		wantBase string
		want     bool // a conflict is detected after the rename
	}{
		{"dirty: the snapshot is the base", true, baseSnapshot, true},
		{"clean: no snapshot, the renamed item's fingerprint is the base", false, baseItem, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			e := newGuardEnv(t)
			buf := captureLog(t)
			now := time.Now()
			o := e.dirtyEdit(t, "a.txt", "base", now)
			e.item(t, "a.txt", fp(o), tt.dirty)
			e.f.seed("a.txt", "remote edit", now.Add(time.Hour)) // changed before the rename
			moved, err := e.g.Features().Move(ctx, o, "b.txt")
			if err != nil {
				t.Fatal(err)
			}
			// What rclone does: the item moves, its fingerprint now comes from
			// the object Move returned (the remote change).
			e.item(t, "b.txt", fp(moved), tt.dirty)
			e.cacheFile(t, "b.txt", localEdit)
			if _, ok := e.g.snaps.get("a.txt"); ok {
				t.Error("snapshot left on the old path")
			}
			if fpb, src := e.g.baseOf("b.txt", e.g.cache.Load()); src != tt.wantBase {
				t.Errorf("base source = %s (%q), want %s", src, fpb, tt.wantBase)
			}
			if _, err := e.copyThrough(moved, localSrc("b.txt")); err != nil {
				t.Fatal(err)
			}
			if got := conflictLogged(buf); got != tt.want {
				t.Errorf("conflict detected = %v, want %v", got, tt.want)
			}
		})
	}
	t.Run("removing the path drops the snapshot", func(t *testing.T) {
		e := newGuardEnv(t)
		o := e.dirtyEdit(t, "a.txt", "base", time.Now())
		moved, err := e.g.Features().Move(context.Background(), o, "b.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := e.g.snaps.get("b.txt"); !ok {
			t.Fatal("no snapshot after the rename of a dirty file")
		}
		if err := moved.Remove(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, ok := e.g.snaps.get("b.txt"); ok {
			t.Error("snapshot outlived the path")
		}
	})
	t.Run("a failed Move leaves the tables alone", func(t *testing.T) {
		e := newGuardEnv(t)
		o := e.dirtyEdit(t, "a.txt", "base", time.Now())
		e.g.transfers.put("a.txt", "fp")
		e.f.fail("Move", errors.New("boom"))
		if _, err := e.g.Features().Move(context.Background(), o, "b.txt"); err == nil {
			t.Fatal("Move succeeded")
		}
		if _, ok := e.g.transfers.get("a.txt"); !ok {
			t.Error("transfer record dropped by a failed Move")
		}
		if _, ok := e.g.snaps.get("b.txt"); ok {
			t.Error("snapshot stored for a Move that failed")
		}
	})
}

// TestGuard_OpenKeepsSnapshot: re-reading a renamed dirty file must not end
// the edit its snapshot belongs to; only a successful upload does.
func TestGuard_OpenKeepsSnapshot(t *testing.T) {
	ctx := context.Background()
	e := newGuardEnv(t)
	o := e.dirtyEdit(t, "a.txt", "base", time.Now())
	moved, err := e.g.Features().Move(ctx, o, "b.txt")
	if err != nil {
		t.Fatal(err)
	}
	rc, err := moved.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = rc.Close()
	if _, ok := e.g.snaps.get("b.txt"); !ok {
		t.Fatal("Open cleared the snapshot")
	}
	if _, ok := e.g.transfers.get("b.txt"); !ok {
		t.Error("Open did not record the transfer")
	}
}

func TestGuard_DirMove_ForgetsPrefix(t *testing.T) {
	e := newGuardEnv(t)
	e.f.seed("d/x", "x", t0)
	for _, k := range []string{"d/x", "d/sub/y", "dd/z"} {
		e.g.snaps.put(k, "fp")
		e.g.transfers.put(k, "fp")
	}
	if err := e.g.Features().DirMove(context.Background(), e.g, "d", "e"); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []*fpTable{e.g.snaps, e.g.transfers} {
		if _, ok := tbl.get("d/x"); ok {
			t.Error("entry under the old prefix kept")
		}
		if _, ok := tbl.get("d/sub/y"); ok {
			t.Error("nested entry under the old prefix kept")
		}
		if _, ok := tbl.get("dd/z"); !ok {
			t.Error("sibling with a common name prefix dropped")
		}
	}
}

// A folder that moved away or was purged takes its recorded failures with it
// (#292 item 5), and the fingerprint tables with it.
func TestGuard_FolderGone_ClearsIssues(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		gone func(g *GuardFs) error
	}{
		{"DirMove", func(g *GuardFs) error { return g.Features().DirMove(ctx, g, "d", "e") }},
		{"Purge", func(g *GuardFs) error { return g.Purge(ctx, "d") }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newGuardEnv(t)
			e.f.seed("d/x", "x", t0)
			keys := []string{"d/x", "d/sub/y", "dd/z"}
			for _, k := range keys {
				e.g.issues.Record(k, codeUploadFailed, "upload", errors.New("boom"))
				e.g.snaps.put(k, "fp")
				e.g.transfers.put(k, "fp")
			}
			if err := tc.gone(e.g); err != nil {
				t.Fatal(err)
			}
			for k, gone := range map[string]bool{"d/x": true, "d/sub/y": true, "dd/z": false} {
				if _, ok := e.g.issues.Lookup(k); ok == gone {
					t.Errorf("issue of %q present = %v, want %v", k, ok, !gone)
				}
				if _, ok := e.g.transfers.get(k); ok == gone {
					t.Errorf("transfer of %q present = %v, want %v", k, ok, !gone)
				}
				if _, ok := e.g.snaps.get(k); ok == gone {
					t.Errorf("snapshot of %q present = %v, want %v", k, ok, !gone)
				}
			}
		})
	}
}

func TestGuard_Unencodable_NoRetryNoWarn(t *testing.T) {
	probeRetryDelay = time.Hour // a retry would hang the test
	t.Cleanup(func() { probeRetryDelay = 10 * time.Millisecond })
	e := newGuardEnv(t)
	buf := captureLog(t)
	if _, src := e.g.baseOf("bad\x01name", e.g.cache.Load()); src != baseNone {
		t.Errorf("source = %s", src)
	}
	if buf.Len() != 0 {
		t.Errorf("logged for a name that has no metadata file: %s", buf)
	}
}
