package syncer

import (
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/asnowfix/home-drive/homedrive/internal/pathfilter"
)

// CleanStaleDownloadTemps removes the ".<name>.homedrive-tmp-<rand>" files a
// crash or kill left under root while a download was in flight (issue #335).
// They are never pushed (pathfilter excludes them); this only reclaims the
// space. Call it before the watcher, puller and bisync start, so it cannot
// remove a live download. It returns the number of files removed and never
// fails: an unreadable subtree or undeletable file is logged and skipped.
func CleanStaleDownloadTemps(root string, log *slog.Logger) int {
	removed := 0
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			log.Warn("stale temp scan: skipping unreadable path", "path", path, "error", err)
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel != "." && pathfilter.IsTrash(rel) {
				return filepath.SkipDir
			}
			return nil
		}
		if !pathfilter.IsDownloadTemp(rel) || !d.Type().IsRegular() {
			return nil
		}
		if rmErr := os.Remove(path); rmErr != nil {
			log.Warn("failed to remove stale download temp file", "path", path, "error", rmErr)
			return nil
		}
		log.Info("removed stale download temp file", "path", path)
		removed++
		return nil
	})
	return removed
}
