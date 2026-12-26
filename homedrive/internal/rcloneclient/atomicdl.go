package rcloneclient

import (
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/pathfilter"
)

// ErrDownloadMismatch reports a completed download whose byte count or MD5
// differs from what the remote advertised. The destination is left untouched.
var ErrDownloadMismatch = errors.New("rcloneclient: downloaded content does not match remote")

// maxTempBase caps the destination name embedded in the temp name so the
// result stays under the 255-byte file name limit.
const maxTempBase = 100

// downloadSpec describes what atomicWrite must verify before the rename.
type downloadSpec struct {
	// size is the expected byte count; negative when unknown.
	size int64
	// md5 is the expected lowercase hex MD5; empty when unavailable.
	md5 string
	// mtime is applied to the file before the rename; zero skips it.
	mtime time.Time
}

// atomicWrite writes the stream produced by src to localPath without ever
// exposing a partial file at localPath (issue #335): the bytes go to a
// ".<name>.homedrive-tmp-<rand>" file in the same directory, which is
// fsynced, checked against spec, given its mtime and renamed over the
// destination. On any error the temp file is removed and an existing
// destination is left as it was.
func atomicWrite(localPath string, spec downloadSpec, src io.Reader) (err error) {
	dir := filepath.Dir(localPath)
	base := filepath.Base(localPath)
	if len(base) > maxTempBase {
		base = base[:maxTempBase]
	}
	f, err := os.CreateTemp(dir, "."+strings.TrimPrefix(base, ".")+pathfilter.DownloadTempInfix+"*")
	if err != nil {
		return fmt.Errorf("create temp for %q: %w", localPath, err)
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()

	var h hash.Hash
	var w io.Writer = f
	if spec.md5 != "" {
		h = md5.New()
		w = io.MultiWriter(f, h)
	}
	n, err := io.Copy(w, src)
	if err != nil {
		return fmt.Errorf("copy to %q: %w", tmp, err)
	}
	if err = verifyDownload(n, h, spec); err != nil {
		return fmt.Errorf("%q: %w", localPath, err)
	}
	if err = f.Sync(); err != nil {
		return fmt.Errorf("sync %q: %w", tmp, err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("close %q: %w", tmp, err)
	}
	if err = os.Chmod(tmp, destMode(localPath)); err != nil {
		return fmt.Errorf("chmod %q: %w", tmp, err)
	}
	if !spec.mtime.IsZero() {
		if err = os.Chtimes(tmp, spec.mtime, spec.mtime); err != nil {
			return fmt.Errorf("chtimes %q: %w", tmp, err)
		}
	}
	if err = os.Rename(tmp, localPath); err != nil {
		return fmt.Errorf("rename %q to %q: %w", tmp, localPath, err)
	}
	return nil
}

// verifyDownload compares the byte count n and the MD5 accumulated in h
// (nil when no MD5 is expected) with spec.
func verifyDownload(n int64, h hash.Hash, spec downloadSpec) error {
	if spec.size >= 0 && n != spec.size {
		return fmt.Errorf("%w: got %d bytes, want %d", ErrDownloadMismatch, n, spec.size)
	}
	if h != nil {
		if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, spec.md5) {
			return fmt.Errorf("%w: md5 %s, want %s", ErrDownloadMismatch, got, spec.md5)
		}
	}
	return nil
}

// destMode keeps the permissions of an existing destination (as the former
// in-place write did) and falls back to 0644 for a new file.
func destMode(localPath string) os.FileMode {
	if info, err := os.Stat(localPath); err == nil && info.Mode().IsRegular() {
		return info.Mode().Perm()
	}
	return 0o644
}
