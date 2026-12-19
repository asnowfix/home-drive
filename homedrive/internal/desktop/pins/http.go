package pins

import (
	"errors"
	"net/http"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
)

// Error codes of the pin endpoints, beyond those of package control.
const (
	CodeBatchTooLarge     = "batch_too_large"
	CodeInvalidPath       = "invalid_path"
	CodePinLimit          = "pin_limit"
	CodeTooManyPins       = "too_many_pins"
	CodeConflictRetry     = "conflict_retry"
	CodePinnedByAncestor  = "pinned_by_ancestor"
	CodeNotPinned         = "not_pinned"
	CodeSizingTimeout     = "sizing_timeout"
	CodeDriveUnreachable  = "drive_unreachable"
	codeShuttingDown      = "shutting_down"
	featurePin            = "pin"
	featureDownloadQueued = "download_queued"
)

type pathsRequest struct {
	Paths []string `json:"paths"`
}

// RegisterHandlers registers GET /v1/pins, POST /v1/pin and POST /v1/unpin
// on srv and adds the pin fields and the "pin" and "download_queued" feature
// tokens to the GET /v1/mount document.
func (s *Service) RegisterHandlers(srv *control.Server) error {
	if err := srv.Handle(http.MethodGet, "/v1/pins", http.HandlerFunc(s.handlePins)); err != nil {
		return err
	}
	if err := srv.Handle(http.MethodPost, "/v1/pin", http.HandlerFunc(s.handlePin)); err != nil {
		return err
	}
	if err := srv.Handle(http.MethodPost, "/v1/unpin", http.HandlerFunc(s.handleUnpin)); err != nil {
		return err
	}
	srv.AddContributor(s)
	return nil
}

// Features implements control.MountContributor.
func (s *Service) Features() []string { return []string{featurePin, featureDownloadQueued} }

// ContributeMount implements control.MountContributor.
func (s *Service) ContributeMount(doc *control.MountDoc) {
	pinned, limit := s.PinnedBytes(), s.LimitBytes()
	doc.Cache.PinnedBytes, doc.Cache.PinLimitBytes = &pinned, &limit
}

// readBatch decodes and bounds a request body; false means it has answered.
func readBatch(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	var req pathsRequest
	if !control.DecodeJSON(w, r, &req) {
		return nil, false
	}
	switch {
	case len(req.Paths) == 0:
		control.WriteError(w, http.StatusBadRequest, control.CodeBadRequest, "paths must hold at least one path")
	case len(req.Paths) > MaxBatch:
		control.WriteError(w, http.StatusRequestEntityTooLarge, CodeBatchTooLarge, "at most 100 paths per request")
	default:
		return req.Paths, true
	}
	return nil, false
}

// handlePins serves GET /v1/pins: the pinned roots with their sizes, their
// total and the pin limit (#326). The total is summed from the same snapshot
// as the list, so the two always agree.
func (s *Service) handlePins(w http.ResponseWriter, _ *http.Request) {
	roots := s.RootSizes()
	var total int64
	for _, r := range roots {
		total += r.Bytes
	}
	control.WriteJSON(w, http.StatusOK, map[string]any{
		"pins": roots, "pinned_bytes": total, "pin_limit_bytes": s.LimitBytes(),
	})
}

func (s *Service) handlePin(w http.ResponseWriter, r *http.Request) {
	paths, ok := readBatch(w, r)
	if !ok {
		return
	}
	res, err := s.Pin(r.Context(), paths)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	control.WriteJSON(w, http.StatusOK, map[string]any{
		"pinned": res.Paths, "pinned_bytes": res.PinnedBytes, "pin_limit_bytes": res.LimitBytes,
	})
}

func (s *Service) handleUnpin(w http.ResponseWriter, r *http.Request) {
	paths, ok := readBatch(w, r)
	if !ok {
		return
	}
	res, err := s.Unpin(r.Context(), paths)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	control.WriteJSON(w, http.StatusOK, map[string]any{"unpinned": res.Paths, "pinned_bytes": res.PinnedBytes})
}

// writeErr maps an operation error to the status and body of the 6.6.2
// table.
func (s *Service) writeErr(w http.ResponseWriter, err error) {
	var (
		lim *LimitError
		anc *AncestorError
		np  *NotPinnedError
		pe  *PathError
	)
	switch {
	case errors.As(err, &lim):
		control.WriteJSON(w, http.StatusConflict, map[string]any{
			"error": lim.Error(), "code": CodePinLimit, "path": lim.Path,
			"item_bytes": lim.ItemBytes, "pinned_bytes_after": lim.PinnedAfter,
			"pin_limit_bytes": lim.LimitBytes, "cap_bytes": lim.CapBytes,
		})
	case errors.As(err, &anc):
		control.WriteJSON(w, http.StatusConflict, map[string]any{
			"error": anc.Error(), "code": CodePinnedByAncestor, "path": anc.Path, "ancestor": anc.Ancestor,
		})
	case errors.As(err, &np):
		control.WriteJSON(w, http.StatusNotFound, map[string]any{"error": np.Error(), "code": CodeNotPinned, "path": np.Path})
	case errors.Is(err, ErrNotExist) && errors.As(err, &pe):
		control.WriteJSON(w, http.StatusNotFound, map[string]any{
			"error": pe.Path + " does not exist", "code": control.CodeNotFound, "path": pe.Path,
		})
	case errors.Is(err, ErrInvalidPath):
		control.WriteError(w, http.StatusBadRequest, CodeInvalidPath, err.Error())
	case errors.Is(err, ErrTooManyPins):
		control.WriteError(w, http.StatusConflict, CodeTooManyPins, err.Error())
	case errors.Is(err, ErrBusy):
		control.WriteError(w, http.StatusConflict, CodeConflictRetry, "the pin set changed during the request; try again")
	case errors.Is(err, ErrSizingTimeout):
		control.WriteError(w, http.StatusServiceUnavailable, CodeSizingTimeout, "sizing the folder took too long; nothing was pinned")
	case errors.Is(err, ErrDriveUnreachable):
		control.WriteError(w, http.StatusServiceUnavailable, CodeDriveUnreachable, "Google Drive could not be listed; nothing was pinned")
	case errors.Is(err, ErrStopped):
		control.WriteError(w, http.StatusServiceUnavailable, codeShuttingDown, "the agent is shutting down")
	default:
		s.log.Error("pin request failed", "op", "pin", "error", err)
		control.WriteError(w, http.StatusInternalServerError, control.CodeInternal, "internal error")
	}
}
