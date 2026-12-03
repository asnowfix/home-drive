package pins

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
)

// storeFile is the persisted pin set, below the state directory.
const storeFile = "pins.json"

const storeVersion = 1

type storeDoc struct {
	Version int         `json:"version"`
	Roots   []storeRoot `json:"roots"`
}

type storeRoot struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// store persists the set of pinned roots. With 256 entries at most, one JSON
// file rewritten atomically (temporary file, fsync, rename) is simpler than
// an embedded database and is written only when the set or a size changes.
type store struct {
	path string // "" keeps the set in memory only (tests)
}

func newStore(dir string) *store {
	if dir == "" {
		return &store{}
	}
	return &store{path: filepath.Join(dir, storeFile)}
}

// load reads the pin set. A missing file is an empty set. A file that is
// not valid JSON is moved aside (so the evidence is kept) and gives an empty
// set: a damaged pin list must not stop the mount. Any other read error
// (permissions, I/O) is returned: starting empty would let the next save
// overwrite pins that are only temporarily unreadable. Invalid, nested or
// surplus entries are dropped.
func (s *store) load(log *slog.Logger) (map[string]int64, error) {
	roots := make(map[string]int64)
	if s.path == "" {
		return roots, nil
	}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return roots, nil
	}
	if err != nil {
		return nil, fmt.Errorf("pins: read store: %w", err)
	}
	var doc storeDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		bad := s.path + ".corrupt"
		log.Error("pin store is not valid JSON, starting with no pins", "op", "pins", "error", err, "moved_to", bad)
		if rerr := os.Rename(s.path, bad); rerr != nil {
			return nil, fmt.Errorf("pins: move corrupt store aside: %w", rerr)
		}
		return roots, nil
	}
	for _, r := range doc.Roots {
		p, err := CleanPath(r.Path)
		if err != nil || r.Bytes < 0 || len(roots) >= MaxRoots {
			log.Warn("pin store entry dropped", "op", "pins", "path", r.Path)
			continue
		}
		roots[p] = r.Bytes
	}
	return dropNested(roots), nil
}

// dropNested removes roots that lie below another root.
func dropNested(roots map[string]int64) map[string]int64 {
	for p := range roots {
		for q := parentOf(p); q != ""; q = parentOf(q) {
			if _, ok := roots[q]; ok {
				delete(roots, p)
				break
			}
		}
	}
	return roots
}

// save writes the set atomically.
func (s *store) save(roots map[string]int64) error {
	if s.path == "" {
		return nil
	}
	doc := storeDoc{Version: storeVersion, Roots: make([]storeRoot, 0, len(roots))}
	for p, n := range roots {
		doc.Roots = append(doc.Roots, storeRoot{Path: p, Bytes: n})
	}
	sort.Slice(doc.Roots, func(i, j int) bool { return doc.Roots[i].Path < doc.Roots[j].Path })
	b, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("pins: encode store: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), storeFile+".tmp-*")
	if err != nil {
		return fmt.Errorf("pins: write store: %w", err)
	}
	name := tmp.Name()
	_, werr := tmp.Write(b)
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(name, s.path)
	}
	if werr == nil {
		werr = syncDir(filepath.Dir(s.path))
	}
	if werr != nil {
		_ = os.Remove(name)
		return fmt.Errorf("pins: write store: %w", werr)
	}
	return nil
}

// syncDir makes a rename durable by fsyncing the parent directory.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}
