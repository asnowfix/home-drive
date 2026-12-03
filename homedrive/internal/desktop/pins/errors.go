package pins

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Sentinel errors of the pin operations. The HTTP layer maps each to a
// status and code of the 6.6.2 table.
var (
	// ErrSizingTimeout: sizing a folder passed the deadline; nothing was
	// pinned (503 sizing_timeout).
	ErrSizingTimeout = errors.New("pins: sizing took too long")
	// ErrDriveUnreachable: listing the folder failed for a reason other than
	// a missing path (503 drive_unreachable).
	ErrDriveUnreachable = errors.New("pins: Drive is unreachable")
	// ErrTooManyPins: the request would exceed MaxRoots (409 too_many_pins).
	ErrTooManyPins = errors.New("pins: too many pinned items")
	// ErrBusy: the pin set changed under the request three times in a row,
	// so it could not be applied; retrying is safe (409 conflict_retry).
	ErrBusy = errors.New("pins: the pin set kept changing during the request")
	// ErrStopped: the service is shutting down.
	ErrStopped = errors.New("pins: shutting down")
)

// PathError attaches the offending request path to an error.
type PathError struct {
	Path string
	Err  error
}

func (e *PathError) Error() string { return fmt.Sprintf("%s: %v", e.Path, e.Err) }
func (e *PathError) Unwrap() error { return e.Err }

// AncestorError: the path is pinned only through Ancestor (409
// pinned_by_ancestor on unpin).
type AncestorError struct {
	Path, Ancestor string
}

func (e *AncestorError) Error() string {
	return fmt.Sprintf("%q is pinned through %q; unpin that folder instead", e.Path, e.Ancestor)
}

// NotPinnedError: the path is neither pinned nor below a pinned folder (404
// not_pinned).
type NotPinnedError struct{ Path string }

func (e *NotPinnedError) Error() string { return fmt.Sprintf("%q is not pinned", e.Path) }

// LimitError is the refusal of the 80% rule (409 pin_limit). Its message is
// the sentence of design section 6.4 without the "Not pinned:" prefix.
type LimitError struct {
	Path        string
	ItemBytes   int64 // size of the item being pinned
	PinnedAfter int64 // pinned bytes the request would leave
	LimitBytes  int64 // floor(0.8 * cap)
	CapBytes    int64
}

func (e *LimitError) Error() string {
	return fmt.Sprintf("%q needs %s. Pinned items would use %s, above the pin limit of %s (80%% of the %s cache).",
		e.Path, FormatBytes(e.ItemBytes), FormatBytes(e.PinnedAfter), FormatBytes(e.LimitBytes), FormatBytes(e.CapBytes))
}

// FormatBytes renders n in binary units for the refusal sentence: one
// decimal below 100 units, none above ("180 GiB", "4.5 GiB", "512 MiB").
func FormatBytes(n int64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	v := float64(n)
	i := 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	prec := 1
	if v >= 100 || i == 0 {
		prec = 0
	}
	s := strconv.FormatFloat(v, 'f', prec, 64)
	if prec > 0 {
		s = strings.TrimSuffix(s, ".0")
	}
	return s + " " + units[i]
}
