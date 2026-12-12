package desktop

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// FlushState is a snapshot of the VFS cache as the shutdown wait sees it.
type FlushState struct {
	// UploadsQueued counts dirty items waiting in the write-back queue,
	// including those still inside rclone's write-back delay.
	UploadsQueued int
	// UploadsInProgress counts uploads running right now.
	UploadsInProgress int
	// Busy is true while any cache item is open or dirty. rclone exposes no
	// public count of open items, so this is a flag, not a number.
	Busy bool
}

// Dirty is the number of items that still need an upload.
func (s FlushState) Dirty() int { return s.UploadsQueued + s.UploadsInProgress }

// HeldOpen reports whether files are held open with nothing left to upload:
// read-only opens, or a file open for write that has not been closed yet.
func (s FlushState) HeldOpen() bool { return s.Busy && s.Dirty() == 0 }

// flushPoll is how often the flush wait re-reads the cache state.
const flushPoll = 100 * time.Millisecond

// Mount is a live mount as the lifecycle code sees it. The production
// implementation wraps rclone's mountlib.MountPoint (mounter_rclone.go); tests
// inject a fake, so shutdown sequencing is verified without FUSE.
type Mount interface {
	// FlushState reports what keeps the mount from being idle: uploads
	// waiting or running (dirty items) and whether anything else is open.
	// It must not log.
	FlushState() FlushState
	// Unmount unmounts the filesystem. It fails with EBUSY while a process
	// still holds a file open.
	Unmount() error
	// LazyUnmount detaches the mount immediately (fusermount3 -u -z); the
	// kernel finishes the unmount when the last user goes away.
	LazyUnmount() error
	// Close stops the VFS background work. Call it after unmounting.
	Close()
	// Done receives once when the FUSE server loop has ended.
	Done() <-chan error
}

// shutdownGrace bounds the wait for the FUSE server loop to end after an
// unmount (the unit's TimeoutStopSec leaves room for it).
const shutdownGrace = 5 * time.Second

// ShutdownResult describes how a shutdown went.
type ShutdownResult struct {
	// FlushTimedOut is true when uploads were still pending after the
	// flush timeout; the dirty items stay in the cache and rclone re-queues
	// them at the next start.
	FlushTimedOut bool
	// Lazy is true when the unmount had to fall back to a lazy unmount.
	Lazy bool
}

// Shutdown flushes then unmounts: it announces STOPPING, waits up to
// flushTimeout for queued and in-progress uploads, unmounts, falls back to a
// lazy unmount on EBUSY, and finally stops the VFS. Dirty items that were not
// uploaded stay in the cache.
func Shutdown(m Mount, n Notifier, flushTimeout time.Duration, log *slog.Logger) (ShutdownResult, error) {
	var res ShutdownResult
	if err := n.Stopping(); err != nil {
		log.Warn("sd_notify STOPPING failed", "error", err)
	}
	defer m.Close()

	res.FlushTimedOut = !FlushUploads(m, flushTimeout, log)

	err := m.Unmount()
	if err != nil && isBusy(err) {
		log.Warn("mount is busy, falling back to lazy unmount", "op", "shutdown", "error", err)
		res.Lazy = true
		err = m.LazyUnmount()
	}
	if err != nil {
		return res, fmt.Errorf("desktop: unmount: %w", err)
	}
	waitDone(m, log)
	return res, nil
}

// FlushUploads waits up to timeout for dirty items to upload and reports
// whether none is left. Files merely held open (a viewer on a PDF) are not
// waited for: they cannot be flushed, only the unmount's lazy fallback deals
// with them. The log says which of the two is the case, with counts and never
// file names.
//
// It polls the cache state itself instead of calling rclone's
// VFS.WaitForWriters (#309): that one counts read-only opens as "in use" and,
// when its timeout expires, logs vfs.cache.Dump() (a multi-line plain-text
// dump of every cache item, file names included) into the journal. Polling
// keeps that dump out and lets the wait stop as soon as nothing is dirty.
func FlushUploads(m Mount, timeout time.Duration, log *slog.Logger) bool {
	poll := min(flushPoll, max(timeout/10, time.Millisecond)) // short timeouts (tests) poll faster
	return flushUploads(m, timeout, poll, log)
}

func flushUploads(m Mount, timeout, poll time.Duration, log *slog.Logger) bool {
	var last atomic.Value // FlushState
	last.Store(m.FlushState())
	state := func() FlushState { return last.Load().(FlushState) }
	if state().Dirty() > 0 {
		// The poll runs in a goroutine so the bound holds even if the
		// state query blocks (rclone may list a directory while counting);
		// it ends with the process at worst.
		stop := make(chan struct{})
		defer close(stop)
		idle := make(chan struct{})
		go func() {
			defer close(idle)
			for state().Dirty() > 0 {
				select {
				case <-stop:
					return
				case <-time.After(poll):
				}
				last.Store(m.FlushState())
			}
		}()
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-idle:
		case <-timer.C:
		}
	}
	st := state()
	switch {
	case st.Dirty() > 0:
		log.Warn("uploads still pending at flush timeout; dirty items stay in the cache and re-upload at next start",
			"op", "shutdown", "duration_ms", timeout.Milliseconds(),
			"dirty_queued", st.UploadsQueued, "dirty_in_progress", st.UploadsInProgress)
		return false
	case st.HeldOpen():
		log.Info("files held open, nothing to upload; not waiting",
			"op", "shutdown", "dirty", 0, "held_open", true)
	}
	return true
}

func waitDone(m Mount, log *slog.Logger) {
	timer := time.NewTimer(shutdownGrace)
	defer timer.Stop()
	select {
	case err := <-m.Done():
		if err != nil {
			log.Warn("FUSE server ended with an error", "op", "shutdown", "error", err)
		}
	case <-timer.C:
		log.Warn("FUSE server did not end after unmount", "op", "shutdown", "duration_ms", shutdownGrace.Milliseconds())
	}
}

// isBusy reports whether an unmount error means "a file is still open".
// go-fuse's Server.Unmount returns the fusermount stderr as a plain string
// error (no typed errno), so besides errors.Is(err, EBUSY) the message is
// matched on "busy" ("Device or resource busy").
func isBusy(err error) bool {
	return errors.Is(err, syscall.EBUSY) || strings.Contains(strings.ToLower(err.Error()), "busy")
}
