package desktop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"sync"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"

	// Desktop-only rclone packages (see the homedrive-rclone-import skill):
	// the CI grep restricts them to this package and cmd/homedrive/mount*.go.
	_ "github.com/rclone/rclone/cmd/mount2" // registers the "mount2" FUSE binding with mountlib
	"github.com/rclone/rclone/cmd/mountlib"
	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/vfs/vfscommon"
)

// mountType is the rclone FUSE binding used: pure Go (hanwen/go-fuse), no cgo.
const mountType = "mount2"

// ErrNoMountSupport is returned on platforms where mount2 is not built.
var ErrNoMountSupport = errors.New("desktop: FUSE mount (mount2) is not supported on this platform")

// RcloneMounter is the production Mounter: rclone vfs (cache mode full)
// served through cmd/mount2.
type RcloneMounter struct {
	// OpenFs opens the remote; nil selects rclone's fs.NewFs. Tests inject a
	// local-backend Fs here (in _test.go only).
	OpenFs func(ctx context.Context, remote string) (rclonefs.Fs, error)
}

// Mount implements Mounter. It touches no Google API itself beyond what
// opening the remote does.
func (r RcloneMounter) Mount(ctx context.Context, spec Spec) (Mount, error) {
	open := r.OpenFs
	if open == nil {
		open = rclonefs.NewFs
	}
	_, mountFn := mountlib.ResolveMountMethod(mountType)
	if mountFn == nil {
		return nil, ErrNoMountSupport
	}
	if err := prepareRclone(spec); err != nil {
		return nil, err
	}
	// Google files appear as link files (gdoclink.go), not as empty exports.
	f, err := open(ctx, withLinkExport(spec.Remote))
	if err != nil {
		return nil, fmt.Errorf("desktop: open remote %q: %w", spec.Remote, err)
	}
	// The VFS uploads through this Fs: GuardFs is the seam where homedrive
	// sees an upload before it happens (desktop-conflicts.md section 5).
	vopt := vfsOptions(spec)
	// A move's destination lookup is answered from a listing no older than
	// the VFS's own directory cache (guardfree.go).
	guard := NewGuardFs(ctx, f,
		withBounds(remoteOptions{CallTimeout: spec.CallTimeout, Log: slog.Default()}),
		withDestListing(time.Duration(vopt.DirCacheTime)))
	audit := guard.openAudit(spec.StateDir)
	mp := mountlib.NewMountPoint(mountFn, spec.MountPoint, guard, mountOptions(spec), vopt)
	// Mount (not mountlib's cobra command): that command would notify
	// systemd and install its own signal handling; homedrive owns both.
	if _, err := mp.Mount(); err != nil {
		closeQuietly(audit)
		label, confined := appArmorLabel()
		return nil, withAppArmorHint(fmt.Errorf("desktop: %w", err), label, confined)
	}
	// rclone disables the cache with only a log line (#234): refuse to run
	// uncached, since cap, eviction and pinning all depend on it.
	if err := requireDiskCache(mp.VFS.Stats()); err != nil {
		return nil, errors.Join(err, abortMount(mp, audit))
	}
	// Uploads fail retryably until the guard knows where the cache metadata is.
	if !guard.attachVFS(mp.VFS.Stats(), vopt.FastFingerprint) {
		err := fmt.Errorf("desktop: VFS reports no cache metadata path: %w", ErrVFSCacheDisabled)
		return nil, errors.Join(err, abortMount(mp, audit))
	}
	return &rcloneMount{mp: mp, guard: guard, audit: audit}, nil
}

// abortMount undoes a mount that did not become usable: unmount first (it
// shuts the VFS down, whose last uploads write audit lines), then close the
// audit log. It returns the unmount error, if any.
func abortMount(mp *mountlib.MountPoint, audit io.Closer) error {
	err := mp.Unmount()
	closeQuietly(audit)
	if err != nil {
		return fmt.Errorf("desktop: unmount: %w", err)
	}
	return nil
}

var (
	globalOptionsOnce sync.Once
	globalOptionsErr  error
)

// prepareRclone points rclone at homedrive's own token file and cache dir.
// rclone's vfs writes only below config.GetCacheDir(): vfs/<remote>/ for data
// and vfsMeta/<remote>/ for metadata (vfs/vfscache/cache.go).
func prepareRclone(spec Spec) error {
	// Loads the defaults of every registered option block (vfs, mount, main).
	// It also reads RCLONE_* environment variables, which can only affect
	// options desktop.yaml does not expose; every option it does expose is
	// overwritten from the Spec afterwards.
	// Once per process: a second call rewrites the global option structs
	// while a previous VFS (a test's, in practice) may still read them.
	globalOptionsOnce.Do(func() { globalOptionsErr = rclonefs.GlobalOptionsInit() })
	if globalOptionsErr != nil {
		return fmt.Errorf("desktop: initialise rclone options: %w", globalOptionsErr)
	}
	configfile.Install()
	if err := config.SetConfigPath(spec.TokenFile); err != nil {
		return fmt.Errorf("desktop: set token file %q: %w", spec.TokenFile, err)
	}
	if err := config.SetCacheDir(spec.CacheDir); err != nil {
		return fmt.Errorf("desktop: set cache dir %q: %w", spec.CacheDir, err)
	}
	applyNetworkOptions(spec)
	return nil
}

// applyNetworkOptions sets rclone's process-global network bounds for desktop
// mode (design desktop-guardfs.md section 5.6). Only prepareRclone calls it,
// and only `homedrive mount` runs prepareRclone: NAS mode keeps rclone's
// defaults.
func applyNetworkOptions(spec Spec) {
	ci := rclonefs.GetConfig(context.Background())
	idle := spec.IdleTimeout
	if idle <= 0 {
		idle = DefaultIdleTimeout
	}
	ci.ConnectTimeout = rclonefs.Duration(ConnectTimeout)
	ci.Timeout = rclonefs.Duration(idle)
	ci.LowLevelRetries = LowLevelRetries
}

func vfsOptions(spec Spec) *vfscommon.Options {
	o := vfscommon.Opt // defaults, see prepareRclone
	o.CacheMode = vfscommon.CacheModeFull
	o.CacheMaxSize = rclonefs.SizeSuffix(spec.CacheMaxSize)
	o.CacheMinFreeSpace = rclonefs.SizeSuffix(spec.MinFreeSpace)
	o.CacheMaxAge = rclonefs.Duration(spec.CacheMaxAge)
	o.CachePollInterval = rclonefs.Duration(spec.CachePoll)
	o.PollInterval = rclonefs.Duration(spec.PollInterval)
	// No grace period after the last close (#288). rclone keeps the closed
	// item of P alive for 5 s by default; an atomic save (rename over P) in
	// that window leaves the old item's timer running, and its late close
	// stamps the old remote mtime and a Dirty=false metadata over the new
	// file. Cached ranges stay in the metadata, so a re-open does not
	// re-download.
	o.HandleCaching = 0
	return &o
}

func mountOptions(spec Spec) *mountlib.Options {
	o := mountlib.Opt // defaults, see prepareRclone
	o.DeviceName = spec.Remote
	o.VolumeName = "Google Drive"
	return &o
}

// rcloneMount adapts a mountlib.MountPoint to Mount.
type rcloneMount struct {
	mp    *mountlib.MountPoint
	guard *GuardFs
	audit io.Closer // the audit log, nil when it could not be opened
	dirty dirtyTracker
}

// Guard returns the GuardFs the VFS runs over (see guardProvider).
func (m *rcloneMount) Guard() *GuardFs { return m.guard }

// FlushState reads the write-back queue through VFS.Stats() (diskCache
// uploadsQueued / uploadsInProgress), the items marked Dirty in the cache
// metadata (diskCache pathMeta, see dirtyTracker; this covers a file open for
// write) and the open-or-dirty flag from VFS.Busy(). All are public and
// log-free; VFS.WaitForWriters is not used (see FlushUploads).
func (m *rcloneMount) FlushState() FlushState {
	var st FlushState
	if dc, ok := m.mp.VFS.Stats()["diskCache"].(rc.Params); ok {
		st.UploadsQueued, _ = dc["uploadsQueued"].(int)
		st.UploadsInProgress, _ = dc["uploadsInProgress"].(int)
		pathMeta, _ := dc["pathMeta"].(string)
		st.DirtyMetadata = m.dirty.count(pathMeta)
	}
	st.Busy = st.Dirty() > 0 || m.mp.VFS.Busy()
	return st
}

// Unmount calls the binding's unmount directly: MountPoint.Unmount would shut
// the VFS down even when the unmount fails with EBUSY, before the lazy
// fallback has run.
func (m *rcloneMount) Unmount() error {
	if m.mp.UnmountFn == nil {
		return nil
	}
	return m.mp.UnmountFn()
}

func (m *rcloneMount) LazyUnmount() error {
	bin, err := exec.LookPath("fusermount3")
	if err != nil {
		if bin, err = exec.LookPath("fusermount"); err != nil {
			return fmt.Errorf("desktop: lazy unmount: %w", err)
		}
	}
	out, err := exec.Command(bin, "-u", "-z", m.mp.MountPoint).CombinedOutput() //nolint:gosec // fixed binary, configured mount point
	if err != nil {
		return fmt.Errorf("desktop: %s -u -z %q: %w: %s", bin, m.mp.MountPoint, err, out)
	}
	return nil
}

func (m *rcloneMount) Close() {
	m.mp.VFS.Shutdown() // the last uploads, and their audit lines, end here
	closeQuietly(m.audit)
}

func (m *rcloneMount) Done() <-chan error { return m.mp.ErrChan }

// CacheStats implements control.StatsSource from VFS.Stats(). The values it
// reads (bytesUsed, files, outOfSpace, uploadsQueued, uploadsInProgress) are
// the vfs/stats fields of vfs/vfscache.Cache.Stats.
func (m *rcloneMount) CacheStats() (control.CacheStats, bool) {
	if m.mp.VFS == nil {
		return control.CacheStats{}, false
	}
	dc, ok := m.mp.VFS.Stats()["diskCache"].(rc.Params)
	if !ok {
		return control.CacheStats{}, false
	}
	var st control.CacheStats
	st.UsedBytes, _ = dc["bytesUsed"].(int64)
	st.Files, _ = dc["files"].(int)
	st.OutOfSpace, _ = dc["outOfSpace"].(bool)
	st.UploadsQueued, _ = dc["uploadsQueued"].(int)
	st.UploadsInProgress, _ = dc["uploadsInProgress"].(int)
	return st, true
}
