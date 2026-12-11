package desktop

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/cacheprobe"

	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/vfs"
)

// probeFor builds the probe the agent builds, from VFS.Stats().
func probeFor(t *testing.T, v *vfs.VFS) (*cacheprobe.Probe, string) {
	t.Helper()
	dc, ok := v.Stats()["diskCache"].(rc.Params)
	if !ok {
		t.Fatal("VFS.Stats() has no diskCache")
	}
	root, _ := dc["pathMeta"].(string)
	if root == "" {
		t.Fatal("diskCache has no pathMeta")
	}
	return cacheprobe.New(root), root
}

// readThrough opens a file through the VFS, reads n bytes (all when n < 0)
// and closes it, which makes rclone save the item's metadata.
func readThrough(t *testing.T, v *vfs.VFS, name string, n int64) {
	t.Helper()
	h, err := v.OpenFile(name, os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	var r io.Reader = h
	if n >= 0 {
		r = io.LimitReader(h, n)
	}
	if _, err := io.Copy(io.Discard, r); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
}

func waitProbe(t *testing.T, p *cacheprobe.Probe, rel string, want cacheprobe.State) {
	t.Helper()
	var got cacheprobe.State
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got = p.Probe(rel); got == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("Probe(%q) = %q, want %q", rel, got, want)
}

// cacheProbeOnRealVFS pins CacheProbe to the rclone version in go.mod: it
// reads the metadata a real VFS (cache mode full) writes, so a bump of
// rclone that changes the vfsMeta format fails here instead of drawing wrong
// answers in production. The files are only used by this check.
func cacheProbeOnRealVFS(t *testing.T, v *vfs.VFS) {
	p, metaRoot := probeFor(t, v)

	// Never opened: no metadata.
	if got := p.Probe("probe/untouched.bin"); got != cacheprobe.None {
		t.Errorf("untouched = %q, want none", got)
	}

	// Read a few bytes of a large file: some ranges, not all.
	readThrough(t, v, "probe/big.bin", 16)
	waitProbe(t, p, "probe/big.bin", cacheprobe.Partial)
	if in := p.Lookup("probe/big.bin"); in.Size != probeBigSize || in.ATime.IsZero() {
		t.Errorf("Lookup(big) = %+v, want size %d and an access time", in, probeBigSize)
	}

	// Read a whole file.
	readThrough(t, v, "probe/full.bin", -1)
	waitProbe(t, p, "probe/full.bin", cacheprobe.Full)
	readThrough(t, v, "probe/big.bin", -1)
	waitProbe(t, p, "probe/big.bin", cacheprobe.Full)

	// An empty file has nothing to read: rclone either keeps no metadata
	// (none) or records size 0 (full); never partial or unknown.
	readThrough(t, v, "probe/empty.txt", -1)
	time.Sleep(50 * time.Millisecond)
	if got := p.Probe("probe/empty.txt"); got != cacheprobe.None && got != cacheprobe.Full {
		t.Errorf("empty file = %q, want none or full", got)
	}

	// Torn and empty metadata, as a reader can see them while rclone
	// rewrites the file in place: unknown.
	meta := filepath.Join(metaRoot, "probe", "full.bin")
	orig, err := os.ReadFile(meta)
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"torn": string(orig[:len(orig)/2]), "empty": ""} {
		if err := os.WriteFile(meta, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := p.Probe("probe/full.bin"); got != cacheprobe.Unknown {
			t.Errorf("%s metadata = %q, want unknown", name, got)
		}
	}
	if err := os.WriteFile(meta, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := p.Probe("probe/full.bin"); got != cacheprobe.Full {
		t.Errorf("restored metadata = %q, want full", got)
	}
	// The saved JSON keeps the keys the probe parses.
	for _, k := range []string{`"Size"`, `"Rs"`, `"ATime"`, `"Fingerprint"`, `"Dirty"`} {
		if !strings.Contains(string(orig), k) {
			t.Errorf("rclone metadata lacks key %s: %s", k, orig)
		}
	}
}

// fingerprintOnRealVFS pins what the conflict guard relies on: the metadata
// of a cached item carries the fingerprint of the remote version it was taken
// from, and a dirty item keeps that fingerprint when the remote changes.
func fingerprintOnRealVFS(t *testing.T, v *vfs.VFS, remote string) {
	p, _ := probeFor(t, v)
	const name = "probe/dirty.txt"

	readThrough(t, v, name, -1)
	var clean cacheprobe.Info
	waitFor(t, "a clean item with a fingerprint", func() bool {
		clean = p.Lookup(name)
		return clean.Fingerprint != "" && !clean.Dirty
	})

	// A local edit makes the item dirty; the fingerprint is unchanged.
	h, err := v.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.WriteAt([]byte("LOCAL EDIT"), 0); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	var dirty cacheprobe.Info
	waitFor(t, "a dirty item", func() bool { dirty = p.Lookup(name); return dirty.Dirty })
	if dirty.Fingerprint != clean.Fingerprint {
		t.Errorf("fingerprint after a local edit = %q, want %q", dirty.Fingerprint, clean.Fingerprint)
	}

	// The remote changes behind the VFS's back; the dirty item is reopened,
	// which makes rclone compare the fingerprints (item.go _checkObject).
	// A clean control item gets the same remote change: its fingerprint must
	// change, which proves the comparison ran, so the dirty item's unchanged
	// fingerprint is rclone's keep branch (item.go _checkObject).
	const control = "probe/clean2.txt"
	readThrough(t, v, control, -1)
	var ctl cacheprobe.Info
	waitFor(t, "a clean control item", func() bool { ctl = p.Lookup(control); return ctl.Fingerprint != "" })
	for _, n := range []string{name, control} {
		full := filepath.Join(remote, filepath.FromSlash(n))
		if err := os.WriteFile(full, []byte("changed on the remote side"), 0o600); err != nil {
			t.Fatal(err)
		}
		future := time.Now().Add(time.Hour)
		if err := os.Chtimes(full, future, future); err != nil {
			t.Fatal(err)
		}
	}
	v.FlushDirCache()
	readThrough(t, v, name, -1)
	readThrough(t, v, control, -1)
	waitFor(t, "the control item's fingerprint to change", func() bool {
		in := p.Lookup(control)
		return in.State != cacheprobe.Unknown && in.Fingerprint != ctl.Fingerprint
	})
	after := p.Lookup(name)
	if !after.Dirty {
		t.Fatalf("item no longer dirty after the remote change: %+v", after)
	}
	if after.Fingerprint != clean.Fingerprint {
		t.Errorf("a dirty item must keep its old fingerprint: got %q, want %q", after.Fingerprint, clean.Fingerprint)
	}
}
