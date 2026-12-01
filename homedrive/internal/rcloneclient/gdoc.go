package rcloneclient

import (
	"fmt"
	"strings"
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
