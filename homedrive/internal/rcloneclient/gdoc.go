package rcloneclient

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
)

// gdocUpdateMsg is the start of the error rclone's drive backend returns
// when asked to overwrite a Google-native document in place without
// --drive-import-formats (documentObject.Update in backend/drive). rclone
// builds it with fmt.Errorf, so the text is the only handle there is.
const gdocUpdateMsg = "can't update google document type"

// classifyCopyErr maps rclone's refusal to update a Google-native document
// to ErrGoogleDocument, keeping the original error in the chain. Any other
// error is returned unchanged. The string match lives here and nowhere
// else: callers test errors.Is(err, ErrGoogleDocument).
func classifyCopyErr(err error) error {
	if err != nil && strings.Contains(err.Error(), gdocUpdateMsg) {
		return fmt.Errorf("%w: %w", ErrGoogleDocument, err)
	}
	return err
}

// googleAppsPrefix starts every mimeType Drive gives its own item types.
const googleAppsPrefix = "application/vnd.google-apps."

// isGoogleNativeFile reports whether mimeType is a Google-native file (Doc,
// Sheet, Slides, Drawing, Form, Site, ...) that has no bytes to download.
// Folders and shortcuts are not: a folder is synced as a directory, and
// rclone follows a shortcut to its target (issue #321).
func isGoogleNativeFile(mimeType string) bool {
	if !strings.HasPrefix(mimeType, googleAppsPrefix) {
		return false
	}
	switch mimeType {
	case driveFolderMimeType, googleAppsPrefix + "shortcut":
		return false
	}
	return true
}

// isExportedGoogleDoc reports whether a listed object is a Google-native
// file that rclone's drive backend presents under an export extension (a
// Doc as name.docx). Such an object has no stored bytes, so its size is
// unknown (-1) while every real file has size >= 0. Listing it would
// collide with a real file of the same name and make bisync pull and push
// that file on every pass (issue #325). Detected structurally: the drive
// backend does not expose the original Google mimeType on the object.
func isExportedGoogleDoc(o rclonefs.Object) bool {
	return o.Size() < 0
}

// lookupFile resolves remotePath to a stored file, never to a Google-native
// document. rclone's drive NewObject matches a leaf against a document's
// export name too (getRemoteInfoWithExport), so NewObject("X.docx") can
// return the Google Doc X. Every path-based operation goes through here so
// it agrees with the listing, which skips such documents (issues #325,
// #331): a lone document is reported as fs.ErrorObjectNotFound, and when a
// real file shares the path with a document the real file is returned.
// Errors are rclone's sentinels, which callers map to ErrNotFound/ErrIsDir.
func (r *RcloneFS) lookupFile(ctx context.Context, remotePath string) (rclonefs.Object, error) {
	obj, err := r.fsObj.NewObject(ctx, remotePath)
	if err != nil {
		return nil, err
	}
	if !isExportedGoogleDoc(obj) {
		return obj, nil
	}
	// NewObject picked the document. A real file of the same name may sit
	// next to it: the parent listing returns both, and only the real file
	// has a size.
	dir := path.Dir(remotePath)
	if dir == "." {
		dir = ""
	}
	entries, err := r.fsObj.List(ctx, dir)
	if err != nil {
		if errors.Is(err, rclonefs.ErrorDirNotFound) {
			return nil, rclonefs.ErrorObjectNotFound
		}
		return nil, err
	}
	for _, entry := range entries {
		o, ok := entry.(rclonefs.Object)
		if ok && o.Remote() == remotePath && !isExportedGoogleDoc(o) {
			return o, nil
		}
	}
	r.log.Debug("lookup: path names a Google-native file only, treating as absent",
		"op", "lookup", "path", remotePath)
	return nil, rclonefs.ErrorObjectNotFound
}

// shadowedUploadInfo describes a local file to rclone's Object.Update. It
// embeds the existing object only to satisfy the rest of fs.ObjectInfo;
// drive's Update reads Remote, Size and ModTime, overridden here.
type shadowedUploadInfo struct {
	rclonefs.ObjectInfo
	remote  string
	size    int64
	modTime time.Time
}

func (s shadowedUploadInfo) Remote() string                    { return s.remote }
func (s shadowedUploadInfo) Size() int64                       { return s.size }
func (s shadowedUploadInfo) ModTime(context.Context) time.Time { return s.modTime }

// updateShadowedFile handles an upload that rclone refused because its Put
// resolved dstRemote to a Google-native document (rcatErr wraps
// ErrGoogleDocument). If a real file shares the path with that document,
// it is updated in place from the local file src; the document is never
// touched. With no real file, rcatErr is returned unchanged: the upload is
// skipped as before (issue #202).
func (r *RcloneFS) updateShadowedFile(ctx context.Context, src, dstRemote string, rcatErr error) (RemoteObject, error) {
	obj, err := r.lookupFile(ctx, dstRemote)
	if err != nil {
		return RemoteObject{}, rcatErr
	}
	f, err := os.Open(src)
	if err != nil {
		return RemoteObject{}, fmt.Errorf("rcloneclient: copy %q to %q: %w", src, dstRemote, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return RemoteObject{}, fmt.Errorf("rcloneclient: copy %q to %q: %w", src, dstRemote, err)
	}
	in := shadowedUploadInfo{ObjectInfo: obj, remote: dstRemote, size: info.Size(), modTime: info.ModTime()}
	if err := obj.Update(ctx, f, in); err != nil {
		return RemoteObject{}, fmt.Errorf("rcloneclient: update %q shadowed by a Google document: %w", dstRemote, err)
	}
	r.log.Info("upload: updated real file sharing its path with a Google-native file",
		"op", "push", "path", dstRemote)
	return remoteObjectFromRclone(obj), nil
}
