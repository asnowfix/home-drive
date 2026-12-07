package desktop

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/cacheprobe"
)

// A rebased object (D4: the remote won a conflict and the local content was
// kept at the .old.<N>) reads its content through view(). That content object
// must come from g.remote (the boundedFs), or Open on it loses its bound.
func TestGuardObject_RebasedOpenBounded(t *testing.T) {
	r := newBoundedRig(t)
	e := &guardEnv{g: r.g, f: r.h.fakeDriveFs, data: t.TempDir(), meta: t.TempDir()}
	e.g.cache.Store(&guardCache{probe: cacheprobe.New(e.meta), dataRoot: e.data})
	captureLog(t)
	now := time.Now()
	dst := e.dirtyEdit(t, "a.txt", "base", now)
	e.f.seed("a.txt", "remote edit", now.Add(time.Hour)) // newer: the remote wins
	src := fakeSrc{remote: "a.txt", modTime: now, data: localEdit}
	if _, err := e.copyThrough(dst, src); err != nil {
		t.Fatal(err)
	}
	if dst.view() == dst.identity() {
		t.Fatal("dst was not rebased: no content object to read through")
	}
	if e.f.byName("a.txt.old.1") == nil {
		t.Fatal("the local content was not kept at a.txt.old.1")
	}
	if _, ok := dst.view().(*boundedObject); !ok {
		t.Fatalf("content object is %T, want *boundedObject", dst.view())
	}
	r.h.hang("Open")
	ch := r.run(func() error { rc, err := dst.Open(context.Background()); closeIf(rc); return err })
	r.armed(1)
	r.clk.Advance(rigCallTimeout)
	if err := recvErr(t, ch); !errors.Is(err, ErrRemoteTimeout) {
		t.Fatalf("Open of a rebased object hung = %v, want ErrRemoteTimeout within %s", err, rigCallTimeout)
	}
}
