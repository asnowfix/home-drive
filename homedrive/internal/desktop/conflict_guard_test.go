package desktop

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
)

const localEdit = "local edit"

// oldPut is the call that keeps the local content when the remote wins.
const oldPut = "PutUnchecked a.txt.old.1"

// calledWith reports whether the fake saw a call "op path".
func calledWith(f *fakeDriveFs, call string) bool { return slices.Contains(f.callLog(), call) }

// conflictLogged reports whether the log holds a conflict-detected WARN.
func conflictLogged(buf *bytes.Buffer) bool {
	return strings.Contains(buf.String(), "conflict detected")
}

func localSrc(path string) fakeSrc {
	return fakeSrc{remote: path, modTime: time.Now(), data: localEdit}
}

// scenario is one row of the decision table (design 6.4). setup returns the
// object the VFS holds (nil for an upload with no remote object, via Put).
type scenario struct {
	name  string
	setup func(t *testing.T, e *guardEnv) rclonefs.Object
	warn  string // substring expected in the log ("" = none)
	call  string // the one upload call expected ("" = none)
}

func scenarios() []scenario {
	const p = "a.txt"
	now := time.Now()
	held := func(t *testing.T, e *guardEnv) rclonefs.Object {
		o, err := e.g.NewObject(context.Background(), p)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	return []scenario{
		{"no base, not found", func(*testing.T, *guardEnv) rclonefs.Object { return nil }, "", "Put a.txt"},
		{"no base, same MD5", func(t *testing.T, e *guardEnv) rclonefs.Object {
			e.f.seed(p, localEdit, now.Add(time.Hour))
			e.item(t, p, "", true)
			return held(t, e)
		}, "", ""},
		{"no base, remote newer than the cache file", func(t *testing.T, e *guardEnv) rclonefs.Object {
			e.f.seed(p, "remote", now.Add(time.Hour))
			e.item(t, p, "", true)
			e.cacheFile(t, p, localEdit)
			return held(t, e)
		}, "conflict detected", oldPut},
		{"no base, remote older", func(t *testing.T, e *guardEnv) rclonefs.Object {
			e.f.seed(p, "remote", now.Add(-time.Hour))
			e.item(t, p, "", true)
			e.cacheFile(t, p, localEdit)
			return held(t, e)
		}, "", "Update a.txt"},
		{"base, remote gone", func(t *testing.T, e *guardEnv) rclonefs.Object {
			o := e.dirtyEdit(t, p, "base", now)
			rm, _ := e.f.NewObject(context.Background(), p)
			_ = rm.Remove(context.Background())
			return o
		}, "delete_vs_modify", "Put a.txt"},
		{"base, remote unchanged", func(t *testing.T, e *guardEnv) rclonefs.Object {
			return e.dirtyEdit(t, p, "base", now)
		}, "", "Update a.txt"},
		{"base, remote replaced by an identical file with a new ID", func(t *testing.T, e *guardEnv) rclonefs.Object {
			o := e.dirtyEdit(t, p, "base", now)
			old, _ := e.f.NewObject(context.Background(), p)
			_ = old.Remove(context.Background())
			e.f.seed(p, "base", now)
			return o
		}, "", "Update a.txt"},
		{"base, remote changed to the same content", func(t *testing.T, e *guardEnv) rclonefs.Object {
			o := e.dirtyEdit(t, p, "base", now)
			e.f.seed(p, localEdit, now.Add(time.Hour))
			return o
		}, "", ""},
		{"base, remote changed", func(t *testing.T, e *guardEnv) rclonefs.Object {
			o := e.dirtyEdit(t, p, "base", now)
			e.f.seed(p, "remote edit", now.Add(time.Hour))
			return o
		}, "conflict detected", oldPut},
		{"base, remote touched only", func(t *testing.T, e *guardEnv) rclonefs.Object {
			o := e.dirtyEdit(t, p, "base", now)
			e.f.seed(p, "base", now.Add(time.Hour))
			return o
		}, "", "Update a.txt"},
	}
}

func TestGuard_Detect(t *testing.T) {
	for _, tt := range scenarios() {
		t.Run(tt.name, func(t *testing.T) {
			e := newGuardEnv(t)
			buf := captureLog(t)
			dst := tt.setup(t, e)
			if _, err := e.copyThrough(dst, localSrc("a.txt")); err != nil {
				t.Fatal(err)
			}
			if tt.warn != "" && !strings.Contains(buf.String(), tt.warn) {
				t.Errorf("log %q missing %q", buf.String(), tt.warn)
			}
			if tt.warn == "" && strings.Contains(buf.String(), `"op":"conflict"`) {
				t.Errorf("unexpected conflict log: %s", buf.String())
			}
			for _, call := range []string{"Update a.txt", "Put a.txt", oldPut} {
				if want := call == tt.call; calledWith(e.f, call) != want {
					t.Errorf("%q called = %v, want %v (calls %v)", call, !want, want, e.f.callLog())
				}
			}
			ff := e.f.byName("a.txt")
			if tt.call != oldPut && (ff == nil || string(ff.data) != localEdit) {
				t.Errorf("remote content after upload = %v, want %q", ff, localEdit)
			}
			if tt.call == oldPut && (ff == nil || string(ff.data) == localEdit) {
				t.Errorf("the remote winner was overwritten: %v", ff)
			}
		})
	}
}

// TestGuard_UpdateRebindsDst drives every outcome of the table through the
// steps of operations.Copy that follow Update (verify, then Remove on a
// mismatch): the file just written must never be removed, and dst must
// describe the file now at the path (design M1).
func TestGuard_UpdateRebindsDst(t *testing.T) {
	for _, tt := range scenarios() {
		t.Run(tt.name, func(t *testing.T) {
			e := newGuardEnv(t)
			captureLog(t)
			held := tt.setup(t, e)
			setupCalls := len(e.f.callLog())
			dst, err := e.copyThrough(held, localSrc("a.txt"))
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range e.f.callLog()[setupCalls:] {
				if strings.HasPrefix(c, "Remove") {
					t.Errorf("verify failed, rclone would remove the upload: calls %v", e.f.callLog()[setupCalls:])
				}
			}
			ff := e.f.byName("a.txt")
			if ff == nil || dst.(*guardObject).ID() != ff.id {
				t.Errorf("dst describes %q, the file at the path is %v", dst.(*guardObject).ID(), ff)
			}
		})
	}
}

func TestGuard_AtomicSave(t *testing.T) {
	const p = "doc.txt"
	now := time.Now()
	tests := []struct {
		name     string
		remote   time.Time
		srcMtime time.Time
		open     bool // the last download of p was recorded
		change   bool // the remote changed after that download
		want     bool // a conflict is detected
	}{
		{"transfer record, remote unchanged", now.Add(-time.Hour), now, true, false, false},
		{"transfer record, remote changed since", now.Add(-time.Hour), now, true, true, true},
		{"no record, remote older than the save", now.Add(-time.Hour), now, false, false, false},
		{"no record, remote newer than the save", now.Add(time.Hour), now, false, false, true},
		{"no record, mtime preserved (rsync -a) but remote older", now.Add(-time.Hour), now.Add(-48 * time.Hour), false, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newGuardEnv(t)
			buf := captureLog(t)
			e.f.seed(p, "base", tt.remote)
			if tt.open {
				o, _ := e.g.NewObject(context.Background(), p)
				rc, err := o.Open(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				_ = rc.Close()
			}
			if tt.change {
				e.f.seed(p, "remote edit", tt.remote.Add(time.Hour))
			}
			// The temp file renamed over p arrives with no remote object and
			// an empty fingerprint: GuardFs.Put, base from the transfer record.
			e.item(t, p, "", true)
			e.cacheFile(t, p, localEdit)
			src := fakeSrc{remote: p, modTime: tt.srcMtime, data: localEdit}
			if _, err := e.copyThrough(nil, src); err != nil {
				t.Fatal(err)
			}
			if got := conflictLogged(buf); got != tt.want {
				t.Errorf("conflict detected = %v, want %v: %s", got, tt.want, buf.String())
			}
			if !calledWith(e.f, "Update "+p) && !calledWith(e.f, "PutUnchecked "+p+".old.1") {
				t.Errorf("neither an update by ID nor a copy of the loser: %v", e.f.callLog())
			}
		})
	}
}

func TestGuard_CopyRule(t *testing.T) {
	e := newGuardEnv(t)
	buf := captureLog(t)
	now := time.Now()
	e.f.seed("f.md", "orig", now)
	dst := e.dirtyEdit(t, "f.md.old.1", "base", now)
	e.f.seed("f.md.old.1", "other", now.Add(time.Hour)) // would be a conflict if checked
	if _, err := e.copyThrough(dst, localSrc("f.md.old.1")); err != nil {
		t.Fatal(err)
	}
	if conflictLogged(buf) || !calledWith(e.f, "Update f.md.old.1") {
		t.Errorf("a conflict copy was checked: log %s calls %v", buf, e.f.callLog())
	}
}

func TestGuard_CopyRule_AnyPrefix(t *testing.T) {
	tests := []struct {
		name   string
		path   string
		remote []string // exist on Drive
		cached []string // item metadata only
		want   bool     // a conflict is detected
	}{
		{"deeper suffix exempt when an inner prefix exists", "budget.old.2.old.1", []string{"budget.old.2"}, nil, false},
		{"suffix-like name alone conflicts normally", "budget.old.2", nil, nil, true},
		{"prefix only in the cache", "x.old.1", nil, []string{"x"}, false},
		{"no prefix anywhere", "y.old.1", nil, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newGuardEnv(t)
			buf := captureLog(t)
			now := time.Now()
			dst := e.dirtyEdit(t, tt.path, "base", now)
			e.f.seed(tt.path, "remote edit", now.Add(time.Hour))
			for _, r := range tt.remote {
				e.f.seed(r, "x", now)
			}
			for _, c := range tt.cached {
				e.item(t, c, "", false)
			}
			if _, err := e.copyThrough(dst, localSrc(tt.path)); err != nil {
				t.Fatal(err)
			}
			if got := conflictLogged(buf); got != tt.want {
				t.Errorf("conflict detected = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGuard_NewFile_NoRemote(t *testing.T) {
	e := newGuardEnv(t)
	buf := captureLog(t)
	o, err := e.g.Put(context.Background(), strings.NewReader(localEdit), localSrc("new.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := o.(*guardObject); !ok || conflictLogged(buf) || buf.Len() != 0 {
		t.Errorf("Put = %T, log %q; want a wrapped object and no log", o, buf)
	}
	if _, ok := e.g.transfers.get("new.txt"); !ok {
		t.Error("the upload was not recorded as the last transfer")
	}
}

func TestGuard_GoogleDoc_PassThrough(t *testing.T) {
	e := newGuardEnv(t)
	buf := captureLog(t)
	e.f.seedDoc("notes")
	o, _ := e.g.NewObject(context.Background(), "notes")
	e.item(t, "notes", "", true)
	if err := o.Update(context.Background(), strings.NewReader(localEdit), localSrc("notes")); !errors.Is(err, errFakeGoogleDoc) {
		t.Errorf("Update = %v, want the remote's refusal", err)
	}
	if conflictLogged(buf) {
		t.Errorf("a Google Doc was reported as a conflict: %s", buf)
	}
}

func TestGuard_BaseUnknown_Retryable(t *testing.T) {
	e := newGuardEnv(t)
	e.f.seed("a.txt", "base", time.Now())
	o, _ := e.g.NewObject(context.Background(), "a.txt")
	e.g.cache.Store(nil)
	before := len(e.f.callLog())
	if err := o.Update(context.Background(), strings.NewReader(localEdit), localSrc("a.txt")); !errors.Is(err, errGuardNotReady) {
		t.Errorf("Update = %v, want errGuardNotReady", err)
	}
	if _, err := e.g.Put(context.Background(), strings.NewReader(localEdit), localSrc("b.txt")); !errors.Is(err, errGuardNotReady) {
		t.Errorf("Put = %v, want errGuardNotReady", err)
	}
	if n := len(e.f.callLog()); n != before {
		t.Errorf("remote called %d times before the cache location was known", n-before)
	}
}

func TestGuard_RemoteError_Returned(t *testing.T) {
	e := newGuardEnv(t)
	boom := errors.New("boom")
	e.f.fail("NewObject", boom)
	if _, err := e.g.Put(context.Background(), strings.NewReader(localEdit), localSrc("a.txt")); !errors.Is(err, boom) {
		t.Errorf("Put = %v, want %v", err, boom)
	}
}
