package rcloneclient

import (
	"fmt"
	"strings"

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
