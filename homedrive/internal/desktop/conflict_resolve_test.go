package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/store"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

// resolveEnv is a guardEnv with event, audit and change-injection recorders.
type resolveEnv struct {
	*guardEnv
	ev       *recEvents
	audit    *bytes.Buffer
	injected []string
	log      *bytes.Buffer
}

func newResolveEnv(t *testing.T) *resolveEnv {
	t.Helper()
	r := &resolveEnv{guardEnv: newGuardEnv(t), ev: &recEvents{}, audit: &bytes.Buffer{}}
	r.log = captureLog(t)
	r.g.setConflictSinks(r.ev, store.NewAuditor(r.audit, slog.Default()))
	fn := func(p string, _ rclonefs.EntryType) { r.injected = append(r.injected, p) }
	r.g.relay.set(fn)
	return r
}

// auditLines decodes the audit log.
func (r *resolveEnv) auditLines(t *testing.T) []store.AuditEntry {
	t.Helper()
	var out []store.AuditEntry
	for _, l := range strings.Split(strings.TrimSpace(r.audit.String()), "\n") {
		if l == "" {
			continue
		}
		var e store.AuditEntry
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

// content returns the remote content at name ("" and false when absent).
func (r *resolveEnv) content(name string) (string, bool) {
	ff := r.f.byName(name)
	if ff == nil {
		return "", false
	}
	return string(ff.data), true
}

// conflictAt sets up a dirty a.txt whose remote changed to "remote edit" at
// remoteMtime; the local edit has mtime localMtime.
func (r *resolveEnv) conflictAt(t *testing.T, remoteMtime, localMtime time.Time) (*guardObject, fakeSrc) {
	t.Helper()
	dst := r.dirtyEdit(t, "a.txt", "base", localMtime)
	r.f.seed("a.txt", "remote edit", remoteMtime)
	return dst, fakeSrc{remote: "a.txt", modTime: localMtime, data: localEdit}
}

func TestGuard_Conflict_LocalNewer(t *testing.T) {
	r := newResolveEnv(t)
	now := time.Now()
	dst, src := r.conflictAt(t, now.Add(-time.Hour), now)
	id := r.f.byName("a.txt").id
	if _, err := r.copyThrough(dst, src); err != nil {
		t.Fatal(err)
	}
	if c, _ := r.content("a.txt"); c != localEdit || r.f.byName("a.txt").id != id {
		t.Errorf("a.txt = %q (id %s), want the local edit under id %s", c, r.f.byName("a.txt").id, id)
	}
	if c, ok := r.content("a.txt.old.1"); !ok || c != "remote edit" {
		t.Errorf("a.txt.old.1 = %q, %v; want the remote version", c, ok)
	}
	if !calledWith(r.f, "Copy a.txt -> a.txt.old.1") || calledWith(r.f, oldPut) {
		t.Errorf("calls %v: want a server-side copy and no upload of a copy", r.f.callLog())
	}
	if got := r.ev.topics(); strings.Join(got, ",") != "events/conflict.detected,events/conflict.resolved" {
		t.Errorf("events = %v", got)
	}
	det, res := r.ev.got[0].payload, r.ev.got[1].payload
	if det["type"] != "conflict.detected" || det["path"] != "a.txt" || det["local_mtime"] == nil || det["remote_mtime"] == nil || det["ts"] == nil {
		t.Errorf("detected payload = %v", det)
	}
	if res["resolution"] != "newer_wins:local" || res["kept_old_as"] != "a.txt.old.1" || res["type"] != "conflict.resolved" {
		t.Errorf("resolved payload = %v", res)
	}
	want := store.AuditEntry{Op: "conflict", Path: "a.txt", Resolution: "newer_wins:local", OldPath: "a.txt.old.1"}
	if lines := r.auditLines(t); len(lines) != 1 || lines[0].Op != want.Op || lines[0].Path != want.Path ||
		lines[0].Resolution != want.Resolution || lines[0].OldPath != want.OldPath {
		t.Errorf("audit = %+v, want %+v", lines, want)
	}
	if !contains(r.injected, "a.txt.old.1") {
		t.Errorf("injected %v, want the copy announced to the VFS", r.injected)
	}
}

func TestGuard_Conflict_RemoteNewer(t *testing.T) {
	r := newResolveEnv(t)
	now := time.Now()
	dst, src := r.conflictAt(t, now.Add(time.Hour), now)
	id := r.f.byName("a.txt").id
	if _, err := r.copyThrough(dst, src); err != nil {
		t.Fatal(err)
	}
	if c, _ := r.content("a.txt"); c != "remote edit" {
		t.Errorf("a.txt = %q, the remote winner must be untouched", c)
	}
	if c, ok := r.content("a.txt.old.1"); !ok || c != localEdit {
		t.Errorf("a.txt.old.1 = %q, %v; want the local content", c, ok)
	}
	if dst.ID() != id {
		t.Errorf("dst ID = %s, want the winner's %s", dst.ID(), id)
	}
	if got, _ := dst.Hash(context.Background(), hash.MD5); got != sumMD5([]byte(localEdit), false) || dst.Size() != int64(len(localEdit)) {
		t.Errorf("dst describes size %d md5 %s, want the local content", dst.Size(), got)
	}
	for _, c := range r.f.callLog() {
		if strings.HasPrefix(c, "Remove") || strings.HasPrefix(c, "Update") || strings.HasPrefix(c, "Copy") {
			t.Errorf("unexpected call %q in %v", c, r.f.callLog())
		}
	}
	if !contains(r.injected, "a.txt") {
		t.Errorf("injected %v, want a.txt so the VFS re-lists", r.injected)
	}
	if res := r.ev.got[1].payload; res["resolution"] != "newer_wins:remote" || res["kept_old_as"] != "a.txt.old.1" {
		t.Errorf("resolved payload = %v", res)
	}
}

func TestGuard_Conflict_RemoteNewer_Put(t *testing.T) {
	r := newResolveEnv(t)
	now := time.Now()
	r.f.seed("a.txt", "remote edit", now.Add(time.Hour))
	r.item(t, "a.txt", "", true)
	r.cacheFile(t, "a.txt", localEdit)
	// No remote object held by the VFS (a temp file renamed over a.txt).
	o, err := r.g.Put(context.Background(), strings.NewReader(localEdit), fakeSrc{remote: "a.txt", modTime: now, data: localEdit})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := o.Hash(context.Background(), hash.MD5)
	if o.(*guardObject).ID() != r.f.byName("a.txt").id || got != sumMD5([]byte(localEdit), false) {
		t.Errorf("Put result: id %s md5 %s, want the winner's id and the local content", o.(*guardObject).ID(), got)
	}
}

func TestGuard_Conflict_EqualMtime(t *testing.T) {
	r := newResolveEnv(t)
	mt := time.Now().Truncate(time.Second)
	dst, src := r.conflictAt(t, mt, mt)
	if _, err := r.copyThrough(dst, src); err != nil {
		t.Fatal(err)
	}
	if c, _ := r.content("a.txt"); c != localEdit {
		t.Errorf("a.txt = %q, want local to win on equal mtimes", c)
	}
	if c, _ := r.content("a.txt.old.1"); c != "remote edit" {
		t.Errorf("a.txt.old.1 = %q, want the remote version", c)
	}
	if !strings.Contains(r.log.String(), `"level":"WARN"`) || !strings.Contains(r.log.String(), "equal mtime") {
		t.Errorf("no WARN for equal mtimes: %s", r.log)
	}
}

func TestGuard_OldN_Collision(t *testing.T) {
	tests := []struct {
		name  string
		setup func(r *resolveEnv, t *testing.T)
		want  string
	}{
		{"on Drive", func(r *resolveEnv, _ *testing.T) { r.f.seed("a.txt.old.1", "other", t0) }, "a.txt.old.2"},
		{"only in the cache", func(r *resolveEnv, t *testing.T) { r.item(t, "a.txt.old.1", "", true) }, "a.txt.old.2"},
		{"reserved by a resolution in flight", func(r *resolveEnv, _ *testing.T) {
			_, release, err := r.g.conf.claim(defaultSuffix, "a.txt", func(string) bool { return false })
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(release)
		}, "a.txt.old.2"},
		{"1 and 2 taken", func(r *resolveEnv, _ *testing.T) {
			r.f.seed("a.txt.old.1", "o1", t0)
			r.f.seed("a.txt.old.2", "o2", t0)
		}, "a.txt.old.3"},
		{"a hole is filled", func(r *resolveEnv, _ *testing.T) { r.f.seed("a.txt.old.2", "o2", t0) }, "a.txt.old.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newResolveEnv(t)
			now := time.Now()
			dst, src := r.conflictAt(t, now.Add(-time.Hour), now)
			tt.setup(r, t)
			if _, err := r.copyThrough(dst, src); err != nil {
				t.Fatal(err)
			}
			if c, ok := r.content(tt.want); !ok || c != "remote edit" {
				t.Errorf("%s = %q, %v; calls %v", tt.want, c, ok, r.f.callLog())
			}
			if res := r.ev.got[1].payload["kept_old_as"]; res != tt.want {
				t.Errorf("kept_old_as = %v, want %s", res, tt.want)
			}
		})
	}
}

func TestGuard_CopyFails(t *testing.T) {
	boom := errors.New("quota")
	tests := []struct {
		name   string
		remote time.Duration // remote mtime offset: >0 remote wins
		fail   string
	}{
		{"local newer, server-side copy fails", -time.Hour, "Copy"},
		{"remote newer, upload of the copy fails", time.Hour, "PutUnchecked"},
		{"remote newer, listing for the name fails", time.Hour, "List"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newResolveEnv(t)
			now := time.Now()
			dst, src := r.conflictAt(t, now.Add(tt.remote), now)
			r.f.fail(tt.fail, boom)
			_, err := r.copyThrough(dst, src)
			if !errors.Is(err, boom) {
				t.Fatalf("error = %v, want %v", err, boom)
			}
			if c, _ := r.content("a.txt"); c != "remote edit" {
				t.Errorf("a.txt = %q, Drive must be unchanged", c)
			}
			if _, ok := r.content("a.txt.old.1"); ok {
				t.Error("a copy exists after a failed copy")
			}
			for _, topic := range r.ev.topics() {
				if topic == "events/conflict.resolved" {
					t.Error("conflict.resolved published for a failed resolution")
				}
			}
			if !strings.Contains(r.log.String(), `"level":"ERROR"`) {
				t.Errorf("no ERROR log: %s", r.log)
			}
			if lines := r.auditLines(t); len(lines) != 1 || lines[0].Error == "" || lines[0].Resolution != "" {
				t.Errorf("audit = %+v, want one error line", lines)
			}
		})
	}
}

func TestGuard_RemoteDeleted(t *testing.T) {
	r := newResolveEnv(t)
	dst := r.dirtyEdit(t, "a.txt", "base", time.Now())
	rm, _ := r.f.NewObject(context.Background(), "a.txt")
	if err := rm.Remove(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.copyThrough(dst, localSrc("a.txt")); err != nil {
		t.Fatal(err)
	}
	if c, _ := r.content("a.txt"); c != localEdit {
		t.Errorf("a.txt = %q, want the edit kept", c)
	}
	if _, ok := r.content("a.txt.old.1"); ok {
		t.Error("delete-vs-modify keeps no copy")
	}
	if got := r.ev.topics(); len(got) != 1 || got[0] != "events/conflict.detected" {
		t.Errorf("events = %v, want conflict.detected only", got)
	}
	if p := r.ev.got[0].payload; p["resolution"] != "delete_vs_modify:keep_modified" || p["dry_run"] != false {
		t.Errorf("payload = %v", p)
	}
	if lines := r.auditLines(t); len(lines) != 1 || lines[0].Resolution != "delete_vs_modify:keep_modified" {
		t.Errorf("audit = %+v", lines)
	}
	if dst.ID() != r.f.byName("a.txt").id {
		t.Errorf("dst ID %s does not describe the new file %s", dst.ID(), r.f.byName("a.txt").id)
	}
}

func TestGuard_RemoteRenamed(t *testing.T) {
	r := newResolveEnv(t)
	dst := r.dirtyEdit(t, "a.txt", "base", time.Now())
	moved, _ := r.f.NewObject(context.Background(), "a.txt")
	if _, err := r.f.Move(context.Background(), moved, "b.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.copyThrough(dst, localSrc("a.txt")); err != nil {
		t.Fatal(err)
	}
	if c, _ := r.content("a.txt"); c != localEdit {
		t.Errorf("a.txt = %q, want the edit kept at its path", c)
	}
	if c, _ := r.content("b.txt"); c != "base" {
		t.Errorf("b.txt = %q, the renamed file must keep its own content", c)
	}
	if lines := r.auditLines(t); len(lines) != 1 || lines[0].Resolution != "delete_vs_modify:keep_modified" {
		t.Errorf("audit = %+v", lines)
	}
}

func TestGuard_RetryReusesCopy(t *testing.T) {
	t.Run("local newer: update fails after the copy", func(t *testing.T) {
		r := newResolveEnv(t)
		now := time.Now()
		dst, src := r.conflictAt(t, now.Add(-time.Hour), now)
		boom := errors.New("network")
		r.f.fail("Update", boom)
		if _, err := r.copyThrough(dst, src); !errors.Is(err, boom) {
			t.Fatalf("first attempt: %v", err)
		}
		if _, err := r.copyThrough(dst, src); err != nil {
			t.Fatalf("retry: %v", err)
		}
		copies := 0
		for _, c := range r.f.callLog() {
			if strings.HasPrefix(c, "Copy ") {
				copies++
			}
		}
		if copies != 1 {
			t.Errorf("%d server-side copies, want 1 (the retry reuses it): %v", copies, r.f.callLog())
		}
		if c, _ := r.content("a.txt"); c != localEdit {
			t.Errorf("a.txt = %q after the retry", c)
		}
		if _, ok := r.content("a.txt.old.2"); ok {
			t.Error("a second copy was made")
		}
		if r.ev.topics()[len(r.ev.topics())-1] != "events/conflict.resolved" {
			t.Errorf("events = %v", r.ev.topics())
		}
	})
	t.Run("remote newer: the local content is already next to it", func(t *testing.T) {
		r := newResolveEnv(t)
		now := time.Now()
		dst, src := r.conflictAt(t, now.Add(time.Hour), now)
		r.f.seed("a.txt.old.1", localEdit, now)
		if _, err := r.copyThrough(dst, src); err != nil {
			t.Fatal(err)
		}
		if calledWith(r.f, oldPut) {
			t.Errorf("the local content was uploaded again: %v", r.f.callLog())
		}
		if got, _ := dst.Hash(context.Background(), hash.MD5); got != sumMD5([]byte(localEdit), false) {
			t.Errorf("dst md5 = %s, want the reused copy's", got)
		}
	})
	t.Run("a sibling with other content is not reused", func(t *testing.T) {
		r := newResolveEnv(t)
		now := time.Now()
		dst, src := r.conflictAt(t, now.Add(-time.Hour), now)
		r.f.seed("a.txt.old.1", "unrelated", now)
		if _, err := r.copyThrough(dst, src); err != nil {
			t.Fatal(err)
		}
		if c, _ := r.content("a.txt.old.2"); c != "remote edit" {
			t.Errorf("a.txt.old.2 = %q", c)
		}
	})
}

func contains(l []string, s string) bool {
	for _, v := range l {
		if v == s {
			return true
		}
	}
	return false
}

func TestGuard_Conflict_CorruptCopy(t *testing.T) {
	r := newResolveEnv(t)
	now := time.Now()
	dst, src := r.conflictAt(t, now.Add(time.Hour), now)
	r.f.corruptPut = true
	if _, err := r.copyThrough(dst, src); !errors.Is(err, errCopyMismatch) {
		t.Fatalf("error = %v, want errCopyMismatch", err)
	}
	if c, _ := r.content("a.txt"); c != "remote edit" {
		t.Errorf("the winner was touched: %q", c)
	}
	if _, ok := r.content("a.txt.old.1"); ok {
		t.Error("the corrupt copy was left on Drive")
	}
	if lines := r.auditLines(t); len(lines) != 1 || lines[0].Error == "" {
		t.Errorf("audit = %+v", lines)
	}
}

func TestGuard_OldN_UnknownCacheState(t *testing.T) {
	r := newResolveEnv(t)
	now := time.Now()
	dst, src := r.conflictAt(t, now.Add(-time.Hour), now)
	p := filepath.Join(r.meta, "a.txt.old.1") // unreadable metadata: Unknown
	if err := os.WriteFile(p, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.copyThrough(dst, src); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.content("a.txt.old.2"); !ok {
		t.Errorf("an Unknown cache entry must count as taken: %v", r.f.callLog())
	}
}

func TestGuard_Conflict_RemoteNewer_RecordsCopy(t *testing.T) {
	r := newResolveEnv(t)
	now := time.Now()
	dst, src := r.conflictAt(t, now.Add(time.Hour), now)
	if _, err := r.copyThrough(dst, src); err != nil {
		t.Fatal(err)
	}
	want := fp(dst.view())
	if got, _ := r.g.transfers.get("a.txt"); got != want {
		t.Errorf("transfer record = %q, want the kept copy's %q (the cache holds the local content)", got, want)
	}
}

func TestGuard_Conflict_LocalNewer_NoPathInjection(t *testing.T) {
	r := newResolveEnv(t)
	now := time.Now()
	dst, src := r.conflictAt(t, now.Add(-time.Hour), now)
	if _, err := r.copyThrough(dst, src); err != nil {
		t.Fatal(err)
	}
	if contains(r.injected, "a.txt") {
		t.Errorf("injected %v: the path itself keeps its object when the local edit wins", r.injected)
	}
}

// TestGuard_OldN_NonEncodablePath: cacheprobe answers Unknown for names it
// cannot map; they must still get a free .old.<N> (no cap, no hang).
func TestGuard_OldN_NonEncodablePath(t *testing.T) {
	r := newResolveEnv(t)
	const p = "ctl\x01.txt"
	now := time.Now()
	r.f.seed(p, "remote edit", now.Add(time.Hour))
	r.item(t, p, "", true)
	r.cacheFile(t, p, localEdit)
	done := make(chan error, 1)
	go func() {
		_, err := r.copyThrough(nil, fakeSrc{remote: p, modTime: now, data: localEdit})
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("resolution did not finish: no free .old.<N> found")
	}
	if c, ok := r.content(p + ".old.1"); !ok || c != localEdit {
		t.Errorf("%q = %q, %v", p+".old.1", c, ok)
	}
}

func TestCopyMatches_Cases(t *testing.T) {
	f := newFakeDriveFs()
	src := fakeSrc{remote: "a", data: localEdit}
	sum := sumMD5([]byte(localEdit), false)
	n := int64(len(localEdit))
	tests := []struct {
		name string
		o    *fakeDriveObject
		want bool
	}{
		{"same size and MD5", &fakeDriveObject{f: f, size: n, md5: sum}, true},
		{"no remote MD5", &fakeDriveObject{f: f, size: n}, true},
		{"size differs", &fakeDriveObject{f: f, size: n + 1, md5: sum}, false},
		{"MD5 differs", &fakeDriveObject{f: f, size: n, md5: sumMD5([]byte("x"), false)}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := copyMatches(context.Background(), tt.o, src); got != tt.want {
				t.Errorf("copyMatches = %v, want %v", got, tt.want)
			}
		})
	}
}
