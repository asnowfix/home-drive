package rcloneclient

import (
	"errors"
	"fmt"
	"net/http"

	"google.golang.org/api/googleapi"
)

// reasonStorageQuotaExceeded is the Drive error reason for an upload refused
// because the account has no storage left.
const reasonStorageQuotaExceeded = "storageQuotaExceeded"

// classifyQuotaErr maps a Drive HTTP 403 storageQuotaExceeded response to
// ErrQuotaExhausted, keeping the original error in the chain (issue #337).
// It tests the typed googleapi.Error and its reason, not the message text.
// Any other error is returned unchanged.
func classifyQuotaErr(err error) error {
	var gerr *googleapi.Error
	if err == nil || !errors.As(err, &gerr) || gerr.Code != http.StatusForbidden {
		return err
	}
	for _, e := range gerr.Errors {
		if e.Reason == reasonStorageQuotaExceeded {
			return fmt.Errorf("%w: %w", ErrQuotaExhausted, err)
		}
	}
	return err
}
