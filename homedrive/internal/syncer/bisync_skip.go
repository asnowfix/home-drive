package syncer

import (
	"context"
	"errors"
)

// gdocKey identifies one state of a skipped push to a Google-native
// document: the Drive object (path and ID) and the local file that cannot be
// uploaded over it (mtime and size). Any change re-reports the skip (issue
// #202), mirroring danglingKey for shortcuts.
type gdocKey struct {
	path     string
	remoteID string
	modTime  int64 // local UnixNano
	size     int64 // local bytes
}

func newGdocKey(d FileDiff) gdocKey {
	k := gdocKey{path: d.Path}
	if d.RemoteInfo != nil {
		k.remoteID = d.RemoteInfo.RemoteID
	}
	if d.LocalInfo != nil {
		k.modTime = d.LocalInfo.ModTime.UnixNano()
		k.size = d.LocalInfo.Size
	}
	return k
}

// firstSighting reports whether key is new since the previous pass, and
// remembers it for the next one. The memory is rebuilt every pass, so it
// holds only the skips still present (bounded by the pass's diff count) and
// forgets any that were resolved.
func (b *Bisync) firstSighting(key any) bool {
	if b.skipCur == nil {
		b.skipCur = make(map[any]struct{})
	}
	b.skipCur[key] = struct{}{}
	_, known := b.skipKnown[key]
	return !known
}

// endSkips commits the sightings of a completed pass.
func (b *Bisync) endSkips(ctx context.Context) {
	if ctx.Err() == nil {
		b.skipKnown = b.skipCur
	}
	b.skipCur = nil
}

// skipGoogleDoc handles a push refused because Drive holds a native Google
// document at that path. It is a conflict-type skip, not a failure: nothing
// is journaled, retried or counted as an error, and the Drive object is not
// touched. It reports whether this is the first sighting of that state (the
// only time it is logged at WARN and counted as a conflict).
func (b *Bisync) skipGoogleDoc(d FileDiff, err error) bool {
	if !b.firstSighting(newGdocKey(d)) {
		b.log.Debug("bisync push still skipped (Google document)",
			"path", d.Path, "op", "push", "origin", "local")
		return false
	}
	remoteID := ""
	if d.RemoteInfo != nil {
		remoteID = d.RemoteInfo.RemoteID
	}
	b.log.Warn("bisync push skipped: Drive object is a native Google document",
		"path", d.Path, "op", "push", "origin", "local",
		"remote_id", remoteID,
		"hint", "homedrive never converts or overwrites a Google document; "+
			"rename the local file or the Drive document to sync both",
		"error", err)
	b.auditFile("conflict", d.Path, "skipped:google_document", "")
	b.recordConflict(d)
	return true
}

// skipDangling handles a pull refused because the Drive object is a dangling
// shortcut: one WARN per shortcut state (path, remote ID, mtime), shared key
// with the Puller. Nothing is journaled (a journal entry with no local file
// reads as a local deletion) and the recorder drops the error (countableErr).
func (b *Bisync) skipDangling(d FileDiff, err error) {
	if !b.firstSighting(newDanglingKeyFor(d.Path, d.RemoteInfo)) {
		b.log.Debug("bisync skipping known dangling Drive shortcut",
			"path", d.Path, "op", "pull", "origin", "remote")
		return
	}
	b.log.Warn("bisync skipping dangling Drive shortcut",
		"path", d.Path, "error", err)
}

// isGoogleDocSkip reports whether err is a push refused by a Google-native
// document.
func isGoogleDocSkip(err error) bool { return errors.Is(err, ErrGoogleDocument) }
