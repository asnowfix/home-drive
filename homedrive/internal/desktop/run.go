package desktop

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/feed"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/pins"
	"github.com/asnowfix/home-drive/homedrive/internal/tokenlock"
)

// Spec is the resolved input of a mount: every path absolute, every size and
// interval final.
type Spec struct {
	Remote       string
	MountPoint   string
	TokenFile    string
	CacheDir     string
	StateDir     string
	CacheMaxSize int64
	CacheMaxAge  time.Duration
	MinFreeSpace int64
	CachePoll    time.Duration
	PollInterval time.Duration
	// CallTimeout bounds one metadata call (0 = off); IdleTimeout becomes
	// rclone's Timeout. Zero IdleTimeout selects DefaultIdleTimeout.
	CallTimeout time.Duration
	IdleTimeout time.Duration
}

// Mounter mounts a Spec. The production implementation is RcloneMounter; tests
// inject a fake.
type Mounter interface {
	Mount(ctx context.Context, spec Spec) (Mount, error)
}

// Deps are the injectable collaborators of Run.
type Deps struct {
	Mounter  Mounter
	Notifier Notifier
	Env      Env
	Log      *slog.Logger
	// FilesystemSize, IsMount and FilesystemID override the real probes in
	// tests; nil selects the real ones.
	FilesystemSize func(path string) (int64, error)
	IsMount        func(path string) (bool, error)
	FilesystemID   func(path string) (string, error)
	// RecoverStale lazily unmounts a dead fuse.rclone mount left at path by a
	// crashed process (design desktop-session.md 6.3). It reports whether it
	// did; nil selects the real one.
	RecoverStale func(path string) (bool, error)
	// Version is the build version reported by the control server.
	Version string
	// Feed is the change feed. Producers (the pin endpoints) hold it to Emit;
	// when nil, the control server gets a private one. Run installs it on the
	// control server before ControlSetup runs.
	Feed *feed.Feed
	// ControlSetup, when set, runs after the control server is built and
	// before it listens: later children register their handlers and mount
	// document contributors there (control.Server.Handle, AddContributor,
	// SetSeqSource).
	ControlSetup func(srv *control.Server, m Mount) error
	// PinsSetup, when set, receives the pin service (desktop mode with a
	// real VFS only) before the pinner starts, after setupPins connected the
	// change hook to the feed. A SetOnChange call here replaces that hook.
	PinsSetup func(*pins.Service)
}

func (d *Deps) defaults() {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if d.Notifier == nil {
		d.Notifier = NopNotifier{}
	}
	if d.FilesystemSize == nil {
		d.FilesystemSize = FilesystemSize
	}
}

// Run performs the start-up checks, mounts, signals readiness and serves
// until ctx is cancelled (SIGTERM/SIGINT in production) or the mount ends,
// then flushes and unmounts. Any failed start-up check returns an error
// (the caller exits non-zero) before anything is mounted.
func Run(ctx context.Context, cfg *Config, deps Deps) error {
	deps.defaults()
	log := deps.Log

	release, rt, err := startupChecks(cfg, &deps)
	if err != nil {
		log.Error("start-up check failed, refusing to start", "op", "startup", "error", err)
		return err
	}
	defer release()

	size, err := deps.FilesystemSize(cfg.Cache.Dir)
	if err != nil {
		return fmt.Errorf("desktop: size of cache filesystem: %w", err)
	}
	spec := Spec{
		Remote:       cfg.Remote,
		MountPoint:   cfg.MountPoint,
		TokenFile:    cfg.TokenFile,
		CacheDir:     cfg.Cache.Dir,
		StateDir:     cfg.StateDir,
		CacheMaxSize: cfg.Cache.EffectiveMaxSize(size),
		CacheMaxAge:  cfg.Cache.EffectiveMaxAge(),
		MinFreeSpace: int64(cfg.Cache.MinFreeSpace),
		CachePoll:    cfg.Cache.PollInterval.Duration,
		PollInterval: cfg.PollInterval.Duration,
		CallTimeout:  cfg.CallTimeoutValue(),
		IdleTimeout:  cfg.IdleTimeoutValue(),
	}
	// Computed before mounting, on the parent only, so it never touches FUSE.
	resolved := resolveMountPoint(cfg.MountPoint)
	m, err := deps.Mounter.Mount(ctx, spec)
	if err != nil {
		return fmt.Errorf("desktop: mount %q on %q: %w", spec.Remote, spec.MountPoint, err)
	}
	log.Info("mounted", "op", "mount", "remote", spec.Remote, "path", spec.MountPoint,
		"cache_dir", spec.CacheDir, "cache_max_bytes", spec.CacheMaxSize)
	flush := cfg.Shutdown.FlushTimeout.Duration
	ctl, err := startControl(rt, m, deps, spec, resolved)
	if err != nil {
		log.Error("control server failed to start, unmounting", "op", "control", "error", err)
		if _, serr := Shutdown(m, deps.Notifier, flush, log); serr != nil {
			err = errors.Join(err, serr)
		}
		return err
	}
	// READY only once the control channel is up: the extension finds the
	// agent through it.
	if err := deps.Notifier.Ready(); err != nil {
		log.Warn("sd_notify READY failed", "error", err)
	}
	return serve(ctx, m, deps, flush, ctl)
}

// serve blocks until shutdown is requested or the mount ends on its own.
func serve(ctx context.Context, m Mount, deps Deps, flushTimeout time.Duration, ctl *controlHandle) error {
	log := deps.Log
	select {
	case <-ctx.Done():
		log.Info("shutdown requested, flushing then unmounting", "op", "shutdown")
		ctl.stop(log)
		res, err := Shutdown(m, deps.Notifier, flushTimeout, log)
		if err != nil {
			return err
		}
		log.Info("unmounted", "op", "shutdown", "lazy", res.Lazy, "flush_timed_out", res.FlushTimedOut)
		return nil
	case err := <-ctl.errs():
		// The control channel died: exit non-zero so Restart=on-failure
		// brings the agent back with a working channel.
		log.Error("control server failed, shutting down", "op", "control", "error", err)
		ctl.stop(log)
		if _, serr := Shutdown(m, deps.Notifier, flushTimeout, log); serr != nil {
			err = errors.Join(err, serr)
		}
		return err
	case err := <-m.Done():
		// Unmounted from outside (fusermount3 -u) or the server died.
		ctl.stop(log)
		_ = deps.Notifier.Stopping()
		// Same promise as the SIGTERM path: queued uploads are flushed
		// (bounded) before the cache is shut down, not dropped.
		FlushUploads(m, flushTimeout, log)
		m.Close()
		if err != nil {
			return fmt.Errorf("desktop: mount ended: %w", err)
		}
		log.Warn("mount ended without a shutdown request (unmounted externally?)", "op", "mount")
		return ErrMountEnded
	}
}

// ErrMountEnded is returned when the filesystem was unmounted from outside
// while homedrive was running; the process exits non-zero so a unit with
// Restart=on-failure brings the mount back.
var ErrMountEnded = errors.New("desktop: mount ended without a shutdown request")

// startupChecks runs every check of design sections 8.8 and 10 and returns a
// release function for the token-file lock, held for the process lifetime.
func startupChecks(cfg *Config, deps *Deps) (func(), *control.Runtime, error) {
	log := deps.Log
	nas, err := LoadNASInfo(cfg.NASConfig)
	if err != nil {
		return nil, nil, err
	}
	if err := CheckNASOverlap(cfg.MountPoint, nas); err != nil {
		return nil, nil, err
	}
	if err := CheckPathsOutsideMount(cfg, nas); err != nil {
		return nil, nil, err
	}
	if err := CheckTokenNotNAS(cfg.TokenFile, nas, deps.Env.RcloneDefaultConfig()); err != nil {
		return nil, nil, err
	}
	lock, err := tokenlock.Acquire(cfg.TokenFile)
	if err != nil {
		return nil, nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = lock.Release()
		}
	}()
	if err := checkMountPointRecovering(cfg.MountPoint, deps, CheckMountPoint); err != nil {
		return nil, nil, err
	}
	if err := CheckCacheDir(cfg.Cache.Dir, deps.FilesystemID, nil); err != nil {
		return nil, nil, err
	}
	for _, d := range []string{cfg.StateDir, cfg.RuntimeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, nil, fmt.Errorf("desktop: create %q: %w", d, err)
		}
	}
	// New check, last so every earlier one keeps its place: the runtime dir
	// must be private and the discovery lock free (a second instance on the
	// same runtime dir fails here, before anything is mounted).
	rt, err := control.Prepare(cfg.RuntimeDir)
	if err != nil {
		return nil, nil, err
	}
	log.Info("start-up checks passed", "op", "startup", "nas_config_found", nas != nil,
		"token_file", cfg.TokenFile, "path", cfg.MountPoint)
	ok = true
	return func() { rt.Close(); _ = lock.Release() }, rt, nil
}
