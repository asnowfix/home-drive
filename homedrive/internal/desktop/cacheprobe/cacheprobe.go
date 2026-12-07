// Package cacheprobe tells how much of a file the rclone VFS disk cache
// holds, by reading rclone's own metadata file for it (design
// nautilus-extension.md section 6.7, "CacheProbe").
//
// It imports no rclone package. It depends on an internal rclone format
// whose stability is not promised: the JSON of vfs/vfscache.Info
// (ModTime, ATime, Size, Rs, Fingerprint, Dirty), stored at
// <pathMeta>/<OS-encoded path>. A test in internal/desktop pins this
// behaviour to the rclone version in go.mod against a real VFS, so a bump
// that changes the format fails CI instead of drawing wrong results.
//
// pathMeta comes from VFS.Stats()["diskCache"]["pathMeta"].
package cacheprobe

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// State is how much of a file is resident in the cache.
type State int

// The states of the status item's "cache" field. Unknown is JSON null.
const (
	// Unknown: no answer (feature unavailable, metadata unreadable, empty
	// or torn, a name rclone may encode differently, a directory).
	Unknown State = iota
	// None: no metadata file, the normal state of an on-demand mount.
	None
	// Partial: some bytes are cached, or metadata exists with no range.
	Partial
	// Full: the cached ranges cover [0, Size).
	Full
)

// String returns the status-item value: "", "none", "partial" or "full".
func (s State) String() string {
	switch s {
	case None:
		return "none"
	case Partial:
		return "partial"
	case Full:
		return "full"
	}
	return ""
}

// maxMetaBytes bounds what is read from one metadata file. A file with
// thousands of disjoint ranges is larger and reported Unknown.
const maxMetaBytes = 64 << 10

// Info is what the metadata file says about one path.
type Info struct {
	State State
	// Size is the size rclone cached the file at (0 when State is Unknown
	// or None). A caller that knows the remote size can compare it: a
	// difference means the cached copy is stale.
	Size int64
	// ATime is the cache's last access time for the file.
	ATime time.Time
	// Fingerprint and Dirty are meaningful only when State != Unknown: a
	// missing key reads as "" and false, so an empty Fingerprint means "no
	// base recorded", never "clean".
	//
	// Fingerprint is rclone's fingerprint of the remote object the cached
	// copy was taken from ("" when rclone has not recorded one). A dirty
	// item keeps it when the remote changes, which is how a local edit is
	// told apart from the version it started from.
	Fingerprint string
	// Dirty is true while the cached copy holds local changes not yet
	// uploaded.
	Dirty bool
}

// Probe reads cache metadata below one pathMeta directory.
type Probe struct{ root string }

// New returns a Probe for the pathMeta directory. An empty root gives a
// Probe that always answers Unknown.
func New(pathMeta string) *Probe { return &Probe{root: pathMeta} }

// Probe returns the cache state of the mount-relative path.
func (p *Probe) Probe(rel string) State { return p.Lookup(rel).State }

// Lookup returns the metadata of the mount-relative, slash-separated path.
// It never blocks: the file is opened with O_NOFOLLOW|O_NONBLOCK, at most
// 64 KiB are read, and it never touches the FUSE mount. A nil Probe answers
// Unknown.
func (p *Probe) Lookup(rel string) Info {
	if p == nil || p.root == "" || !encodesAsIs(rel) {
		return Info{}
	}
	b, err := readMeta(filepath.Join(p.root, filepath.FromSlash(rel)))
	if errors.Is(err, os.ErrNotExist) {
		return Info{State: None}
	}
	if err != nil {
		return Info{}
	}
	return parse(b)
}

// meta mirrors the fields of rclone's vfscache.Info that are used. The
// fields have no json tags in rclone, so the keys are the Go names.
type meta struct {
	ATime       time.Time
	Size        int64
	Rs          []struct{ Pos, Size int64 }
	Fingerprint string
	Dirty       bool
}

// parse turns metadata bytes into an Info; empty, torn or unparsable bytes
// (rclone rewrites the file in place, so a reader can see a partial one)
// are Unknown.
func parse(b []byte) Info {
	var m meta
	dec := json.NewDecoder(bytes.NewReader(b))
	if err := dec.Decode(&m); err != nil || m.Size < 0 {
		return Info{}
	}
	var covered int64 // length of the prefix [0, covered) that is cached
	for _, r := range m.Rs {
		if r.Pos < 0 || r.Size < 0 {
			return Info{}
		}
		if r.Pos <= covered && r.Pos+r.Size > covered {
			covered = r.Pos + r.Size
		}
	}
	st := Partial
	if covered >= m.Size {
		st = Full
	}
	return Info{State: st, Size: m.Size, ATime: m.ATime, Fingerprint: m.Fingerprint, Dirty: m.Dirty}
}

// Encodable reports whether Lookup can map rel to a metadata file; a name
// it cannot map is always answered Unknown, so retrying is pointless.
func Encodable(rel string) bool { return encodesAsIs(rel) }

// encodesAsIs reports whether rclone's local-backend encoding leaves the
// name unchanged, so the metadata path is the plain path. On Linux that
// encoder (encoder.Base) rewrites NUL, "/" within a name and the names "."
// and "..", and quote-prefixes names that already contain the replacement
// characters. Control characters and invalid UTF-8 are also answered
// Unknown, as the design says, since they may differ on other platforms.
func encodesAsIs(rel string) bool {
	if rel == "" || !utf8.ValidString(rel) {
		return false
	}
	for _, el := range strings.Split(rel, "/") {
		if el == "" || el == "." || el == ".." {
			return false
		}
	}
	for _, r := range rel {
		switch {
		case r < 0x20 || r == 0x7f:
			return false
		case r == '‛' || r == '／' || r == '．' || r == '␀':
			// the quote rune and the replacements of "/", "." and NUL
			return false
		}
	}
	return true
}

// readFile is the bounded read shared by the platform files.
func readBounded(f *os.File) ([]byte, error) {
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errNotRegular
	}
	b, err := io.ReadAll(io.LimitReader(f, maxMetaBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxMetaBytes {
		return nil, errTooBig
	}
	return b, nil
}

var (
	errNotRegular = errors.New("cacheprobe: not a regular file")
	errTooBig     = errors.New("cacheprobe: metadata too large")
)
