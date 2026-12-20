package rcloneclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	// Single rclone backend -- keep this as the ONLY backend import.
	// Verify with: go tool nm <binary> | grep -c rclone/backend/
	// Imported by name (not "_") because NewRcloneFS asserts fsObj is a
	// *drive.Fs -- see homedrive-rclone-import skill, "Obtaining a typed
	// *drive.Fs for Changes API".
	"github.com/rclone/rclone/backend/drive"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/fs/operations"
	drivev3 "google.golang.org/api/drive/v3"
)

func init() {
	// Install the rclone config file handler so that rclone.conf is
	// loaded automatically when NewFs is called.
	configfile.Install()
}

// RcloneFSConfig holds the configuration for the production rclone wrapper.
type RcloneFSConfig struct {
	// Remote is the rclone remote name with colon, e.g. "gdrive:".
	Remote string

	// ConfigPath is the path to rclone.conf.
	ConfigPath string

	// Exclude is the list of watcher.exclude doublestar glob patterns
	// (config.WatcherConfig.Exclude) also applied to the pull-side walk
	// and Changes API polling, so excluded paths never come back down
	// from Drive (PLAN.md §7, issue #50 point 5 / #54 filter parity).
	Exclude []string

	// IDResolver, when non-nil, resolves the Drive file ID of a Removed
	// change that is not in the in-memory path cache (typically after a
	// restart) from the journal. Nil keeps the previous behaviour: such
	// changes are dropped and the hourly bisync catches them (issue #163).
	IDResolver RemoteIDResolver

	// Log is the structured logger.
	Log *slog.Logger
}

// RcloneFS is the production implementation of RemoteFS backed by rclone
// libraries. It imports only backend/drive to keep the binary small.
type RcloneFS struct {
	remote     string
	remoteName string // rclone.conf section name, e.g. "gdrive"
	fsObj      rclonefs.Fs
	exclude    []string
	log        *slog.Logger
	idResolver RemoteIDResolver

	// mu guards changesSvc and rootID, which are lazily resolved on first
	// use of the Drive Changes API and cached for the life of the process,
	// and oauthChecked/oauthClientConfigured below.
	mu         sync.Mutex
	changesSvc *drivev3.Service
	rootID     string
	pathCache  *idPathCache

	// oauthChecked and oauthClientConfigured cache the last observation
	// from oauthHTTPClient of whether this remote's rclone.conf section
	// has client_id/client_secret set. Read by OAuthStatus (GET /healthz,
	// issue #67) and by pollChanges (to classify a token-refresh failure
	// without parsing error text, via isOAuthClientMissingErr).
	oauthChecked          bool
	oauthClientConfigured bool
}

// buildFsFunc abstracts rclonefs.NewFs so the call-order invariant
// newRcloneFS enforces below is directly unit-testable with a fake, without
// a real rclone backend construction touching the network (see
// TestNewRcloneFS_Ordering* in rclonefs_test.go). Production always passes
// rclonefs.NewFs itself, via NewRcloneFS below.
type buildFsFunc func(ctx context.Context, remote string) (rclonefs.Fs, error)

// NewRcloneFS initializes the rclone backend from the given config.
// It loads rclone.conf and creates the remote Fs object.
func NewRcloneFS(ctx context.Context, cfg RcloneFSConfig) (*RcloneFS, error) {
	return newRcloneFS(ctx, cfg, nil, rclonefs.NewFs)
}

// newRcloneFS is NewRcloneFS's real implementation. validate and buildFs are
// both injectable so the order between them is directly testable with
// fakes for both, without a real OAuth refresh or a real rclone backend
// construction ever touching the network. Production (NewRcloneFS above)
// always passes validate=nil, which defaults to (*RcloneFS).validateOAuthCredential
// -- i.e. exactly the same call production always made -- so the default
// wiring itself, not just the abstract order, is what tests exercise.
//
// The OAuth credential is validated before buildFs is ever called. This
// used to be the other way around (buildFs, i.e. rclonefs.NewFs, ran
// first): rclone's own NewFs does its own eager root-directory lookup for
// the Drive backend, which needs a working token and -- for exactly the
// broken credential validateOAuthCredential exists to catch -- fails first,
// with a generic rclone error, before validateOAuthCredential ever got a
// chance to run. That made the added startup validation (issue #86)
// unreachable for the one failure mode it was built to catch, confirmed
// live against the real #87 credential after issue #86's first PR merged.
// See validateOAuthCredential's doc comment for what is and isn't caught
// and why.
func newRcloneFS(ctx context.Context, cfg RcloneFSConfig, validate func(*RcloneFS, context.Context) error, buildFs buildFsFunc) (*RcloneFS, error) {
	if cfg.ConfigPath != "" {
		if err := config.SetConfigPath(cfg.ConfigPath); err != nil {
			return nil, fmt.Errorf("rcloneclient: set config path %q: %w", cfg.ConfigPath, err)
		}
	}

	remote := cfg.Remote
	if remote == "" {
		return nil, fmt.Errorf("rcloneclient: remote is required")
	}

	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}

	r := &RcloneFS{
		remote:     remote,
		remoteName: remoteSectionName(remote),
		exclude:    cfg.Exclude,
		log:        log,
		idResolver: cfg.IDResolver,
		pathCache:  newIDPathCache(),
	}

	if validate == nil {
		validate = (*RcloneFS).validateOAuthCredential
	}

	// Force an OAuth token refresh now, rather than trusting the cached
	// access token, so a broken or mismatched Drive credential is reported
	// at startup instead of appearing healthy for up to an hour (issue #86).
	// This must run, and fail fast, before buildFs below -- see this
	// function's doc comment for why the order matters.
	if err := validate(r, ctx); err != nil {
		return nil, err
	}

	fsObj, err := buildFs(ctx, remote)
	if err != nil {
		return nil, fmt.Errorf("rcloneclient: init remote %q: %w", remote, err)
	}

	// Only backend/drive is registered in this binary, so NewFs can only
	// ever have returned a *drive.Fs or already failed above -- this is a
	// defensive, documented cast (homedrive-rclone-import skill), not a
	// runtime behavior change.
	if _, ok := fsObj.(*drive.Fs); !ok {
		return nil, fmt.Errorf("rcloneclient: remote %q is not a drive backend (got %T)", remote, fsObj)
	}

	log.Info("rclone remote initialized",
		"remote", remote,
		"config_path", cfg.ConfigPath,
	)

	r.fsObj = fsObj
	return r, nil
}

// CopyFile uploads the local file src into the remote directory dstDir
// (relative to the remote root; "" for the root), keeping its base name and
// modification time. It streams through operations.Rcat rather than
// operations.CopyFile so no local rclone backend needs to be registered
// (only backend/drive is allowed, see the homedrive-rclone-import skill).
func (r *RcloneFS) CopyFile(ctx context.Context, src, dstDir string) (RemoteObject, error) {
	dstRemote := path.Join(dstDir, filepath.Base(src))

	f, err := os.Open(src)
	if err != nil {
		return RemoteObject{}, fmt.Errorf("rcloneclient: copy %q to %q: %w", src, dstRemote, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return RemoteObject{}, fmt.Errorf("rcloneclient: copy %q to %q: %w", src, dstRemote, err)
	}

	// Rcat closes f.
	dstObj, err := operations.Rcat(ctx, r.fsObj, dstRemote, f, info.ModTime(), nil)
	if err != nil {
		return RemoteObject{}, fmt.Errorf("rcloneclient: copy %q to %q: %w", src, dstRemote, classifyCopyErr(err))
	}

	return remoteObjectFromRclone(dstObj), nil
}

// DeleteFile removes the file at the given remote path. A missing object
// is reported as an error wrapping ErrNotFound (matching MemFS) so callers
// can treat "already absent" as the desired end state. A path that names a
// folder is reported as an error wrapping ErrIsDir and nothing is deleted
// (only files are synced; issue #115).
func (r *RcloneFS) DeleteFile(ctx context.Context, remotePath string) error {
	obj, err := r.fsObj.NewObject(ctx, remotePath)
	if err != nil {
		if errors.Is(err, rclonefs.ErrorObjectNotFound) {
			return fmt.Errorf("rcloneclient: delete lookup %q: %w", remotePath, ErrNotFound)
		}
		if errors.Is(err, rclonefs.ErrorIsDir) {
			return fmt.Errorf("rcloneclient: delete lookup %q: %w", remotePath, ErrIsDir)
		}
		return fmt.Errorf("rcloneclient: delete lookup %q: %w", remotePath, err)
	}

	if err := operations.DeleteFile(ctx, obj); err != nil {
		return fmt.Errorf("rcloneclient: delete %q: %w", remotePath, err)
	}
	return nil
}

// MoveFile renames or moves a remote file from src to dst.
func (r *RcloneFS) MoveFile(ctx context.Context, src, dst string) error {
	srcObj, err := r.fsObj.NewObject(ctx, src)
	if err != nil {
		return fmt.Errorf("rcloneclient: move lookup %q: %w", src, err)
	}

	_, err = operations.Move(ctx, r.fsObj, nil, dst, srcObj)
	if err != nil {
		return fmt.Errorf("rcloneclient: move %q to %q: %w", src, dst, err)
	}
	return nil
}

// MoveDir renames or moves a remote directory (and everything under it)
// from src to dst. MoveFile cannot do this: NewObject reports a directory
// as fs.ErrorIsDir (issue #136). operations.DirMove uses the backend's
// server-side DirMove when it has one (Drive: a single Files.Update call,
// PLAN.md section 6) and only falls back to per-file moves otherwise.
// A missing source is reported as an error wrapping ErrNotFound.
func (r *RcloneFS) MoveDir(ctx context.Context, src, dst string) error {
	if err := operations.DirMove(ctx, r.fsObj, src, dst); err != nil {
		// Drive reports fs.ErrorDirNotFound; the local backend a raw os error.
		if errors.Is(err, rclonefs.ErrorDirNotFound) || errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("rcloneclient: move dir %q: %w", src, ErrNotFound)
		}
		return fmt.Errorf("rcloneclient: move dir %q to %q: %w", src, dst, err)
	}
	return nil
}

// Stat returns metadata for the remote object at path.
func (r *RcloneFS) Stat(ctx context.Context, remotePath string) (RemoteObject, error) {
	obj, err := r.fsObj.NewObject(ctx, remotePath)
	if err != nil {
		if errors.Is(err, rclonefs.ErrorObjectNotFound) {
			return RemoteObject{}, fmt.Errorf("rcloneclient: stat %q: %w", remotePath, ErrNotFound)
		}
		return RemoteObject{}, fmt.Errorf("rcloneclient: stat %q: %w", remotePath, err)
	}
	return remoteObjectFromRclone(obj), nil
}

// GetStartPageToken calls the Drive API's changes.getStartPageToken and
// returns a token marking "from now on". The caller (syncer.Puller)
// persists the returned string verbatim; ListChanges recognizes and strips
// the initialSyncPrefix marker to know a full walk is still owed before
// incremental polling can begin (PLAN.md §7.1).
func (r *RcloneFS) GetStartPageToken(ctx context.Context) (string, error) {
	svc, err := r.driveService(ctx)
	if err != nil {
		return "", fmt.Errorf("rcloneclient: build changes client: %w", err)
	}

	tok, err := svc.Changes.GetStartPageToken().SupportsAllDrives(true).Context(ctx).Do()
	if err != nil {
		return "", fmt.Errorf("rcloneclient: changes.getStartPageToken: %w", err)
	}

	return initialSyncPrefix + tok.StartPageToken, nil
}

// ListChanges returns remote changes since the given page token.
//
// A token minted by GetStartPageToken (or an empty token) triggers a full
// recursive walk of the remote, since changes.list only ever reports
// changes *after* a start token, never pre-existing files. Any other token
// is polled incrementally via the real Drive Changes API, returning
// ErrGone (wrapped) on HTTP 410 so the caller resets and re-walks.
func (r *RcloneFS) ListChanges(ctx context.Context, pageToken string) (Changes, error) {
	if pageToken == "" || strings.HasPrefix(pageToken, initialSyncPrefix) {
		return r.fullWalkThenResume(ctx, strings.TrimPrefix(pageToken, initialSyncPrefix))
	}
	return r.pollChanges(ctx, pageToken)
}

// fullWalkThenResume performs the one-time full recursive walk and returns
// resumeToken (a real, unprefixed Drive page token) as NextPageToken so the
// following poll cycle switches to incremental polling. If resumeToken is
// empty, a fresh start token is minted first.
func (r *RcloneFS) fullWalkThenResume(ctx context.Context, resumeToken string) (Changes, error) {
	if resumeToken == "" {
		tok, err := r.GetStartPageToken(ctx)
		if err != nil {
			return Changes{}, err
		}
		resumeToken = strings.TrimPrefix(tok, initialSyncPrefix)
	}

	r.log.Info("ListChanges: full remote walk (initial sync)", "op", "ListChanges")

	var items []Change
	if err := r.listRecursive(ctx, "", &items); err != nil {
		return Changes{}, fmt.Errorf("rcloneclient: walk for initial sync: %w", err)
	}

	r.log.Info("ListChanges: walk complete", "files", len(items))
	return Changes{Items: items, NextPageToken: resumeToken}, nil
}

// listRecursive walks dir on the remote Fs, appending file changes to items
// and seeding the id-path cache (used later by incremental ListChanges
// calls to resolve Drive change parent IDs back into paths). Excluded
// paths are skipped and not recursed into.
func (r *RcloneFS) listRecursive(ctx context.Context, dir string, items *[]Change) error {
	entries, err := r.fsObj.List(ctx, dir)
	if err != nil {
		return fmt.Errorf("list %q: %w", dir, err)
	}
	for _, entry := range entries {
		switch v := entry.(type) {
		case rclonefs.Object:
			ro := remoteObjectFromRclone(v)
			if r.excluded(ro.Path) {
				continue
			}
			r.pathCache.put(ro.RemoteID, ro.Path)
			*items = append(*items, Change{Path: ro.Path, Object: &ro})
		case rclonefs.Directory:
			r.pathCache.put(v.ID(), entry.Remote())
			if r.excluded(entry.Remote()) {
				continue
			}
			if err := r.listRecursive(ctx, entry.Remote(), items); err != nil {
				return err
			}
		}
	}
	return nil
}

// danglingShortcutMimeType is the mime type rclone's backend/drive assigns
// (in resolveShortcut, when the shortcut target returns 404) to a dangling
// Drive shortcut. It is not a real Google mime type; it is pinned to rclone
// v1.75.2 and must be re-checked when rclone is upgraded.
const danglingShortcutMimeType = "application/vnd.google-apps.shortcut.dangling"

// DownloadFile downloads the remote file at remotePath to localPath,
// preserving the remote mtime for loop-prevention.
func (r *RcloneFS) DownloadFile(ctx context.Context, remotePath, localPath string) error {
	obj, err := r.fsObj.NewObject(ctx, remotePath)
	if err != nil {
		return fmt.Errorf("rcloneclient: open remote %q: %w", remotePath, err)
	}

	// rclone's drive backend marks a shortcut whose target is gone with a
	// made-up mime type and only fails later, in Open, with a plain
	// errors.New. Classify it here by structure (issue #82).
	if rclonefs.MimeType(ctx, obj) == danglingShortcutMimeType {
		return fmt.Errorf("rcloneclient: download %q: %w", remotePath, ErrDanglingShortcut)
	}

	rc, err := obj.Open(ctx)
	if err != nil {
		return fmt.Errorf("rcloneclient: open stream %q: %w", remotePath, err)
	}
	defer func() { _ = rc.Close() }()

	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		return fmt.Errorf("rcloneclient: mkdirall for %q: %w", localPath, err)
	}

	f, err := os.Create(localPath)
	if err != nil {
		return fmt.Errorf("rcloneclient: create %q: %w", localPath, err)
	}
	defer func() { _ = f.Close() }()

	if _, err := io.Copy(f, rc); err != nil {
		return fmt.Errorf("rcloneclient: download %q: %w", localPath, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("rcloneclient: close %q: %w", localPath, err)
	}

	mtime := obj.ModTime(ctx)
	if err := os.Chtimes(localPath, mtime, mtime); err != nil {
		r.log.Warn("failed to preserve mtime after download",
			"path", localPath, "error", err)
	}
	return nil
}

// List returns every object under dir, recursively (dir "" is the remote
// root). Object paths are relative to the remote root, like Stat and
// DownloadFile expect. Unlike listRecursive (the Changes walk), it applies no
// watcher.exclude filtering: it feeds the bisync diff, which compares against
// an unfiltered local walk (issue #135). It does seed the id-path cache, so a
// later Removed change (which carries only an ID) for anything bisync has seen
// resolves to a path. The cache is memory only: after a restart it is empty
// until the first bisync pass (or the Changes full walk) has run, and a
// Removed change for an unknown ID is dropped until then (issue #152).
func (r *RcloneFS) List(ctx context.Context, dir string) ([]RemoteObject, error) {
	var objs []RemoteObject
	if err := r.listObjects(ctx, dir, &objs); err != nil {
		if dir != "" && errors.Is(err, rclonefs.ErrorDirNotFound) {
			// a directory that does not exist holds no objects; the puller
			// uses this to confirm a deleted folder is really gone
			return nil, nil
		}
		return nil, err
	}
	return objs, nil
}

// listObjects appends every object under dir to objs, descending into
// sub-directories.
func (r *RcloneFS) listObjects(ctx context.Context, dir string, objs *[]RemoteObject) error {
	entries, err := r.fsObj.List(ctx, dir)
	if err != nil {
		return fmt.Errorf("rcloneclient: list %q: %w", dir, err)
	}
	for _, entry := range entries {
		switch v := entry.(type) {
		case rclonefs.Object:
			if isExportedGoogleDoc(v) {
				// A Google-native file listed under its export extension
				// (Doc -> .docx): nothing to download, and it can share a
				// path with a real file, which must win (issue #325).
				r.log.Debug("list: skipping Google-native file",
					"op", "list", "path", v.Remote())
				continue
			}
			ro := remoteObjectFromRclone(v)
			r.pathCache.put(ro.RemoteID, ro.Path)
			*objs = append(*objs, ro)
		case rclonefs.Directory:
			r.pathCache.put(v.ID(), entry.Remote())
			if err := r.listObjects(ctx, entry.Remote(), objs); err != nil {
				return err
			}
		}
	}
	return nil
}

// Quota returns the current remote storage usage via fs.About.
func (r *RcloneFS) Quota(ctx context.Context) (Quota, error) {
	abouter, ok := r.fsObj.(rclonefs.Abouter)
	if !ok {
		return Quota{}, fmt.Errorf("rcloneclient: remote does not support About")
	}

	usage, err := abouter.About(ctx)
	if err != nil {
		return Quota{}, fmt.Errorf("rcloneclient: quota: %w", err)
	}

	q := Quota{}
	if usage.Used != nil {
		q.Used = *usage.Used
	}
	if usage.Total != nil {
		q.Total = *usage.Total
	} else {
		q.Total = -1
	}

	return q, nil
}

// remoteObjectFromRclone converts an rclone Object to our RemoteObject type.
func remoteObjectFromRclone(obj rclonefs.Object) RemoteObject {
	ro := RemoteObject{
		Path:    obj.Remote(),
		Size:    obj.Size(),
		ModTime: obj.ModTime(context.Background()),
	}

	// Extract the remote ID if the object supports it.
	if ider, ok := obj.(rclonefs.IDer); ok {
		ro.RemoteID = ider.ID()
	}

	// MD5 extraction requires fs/hash which would add rclone backend imports
	// beyond the allowed set; omitted until the Drive Changes API needs it.

	return ro
}
