package control

import (
	"encoding/json"
	"errors"
	"net/http"
)

// CodeBadRequest is the error code for a body that cannot be decoded.
const CodeBadRequest = "bad_request"

// DecodeJSON decodes the request body into v. On failure it has already
// answered and returns false: 413 body_too_large when the 1 MiB limit was
// hit, 400 bad_request for anything else (empty body, bad JSON, trailing
// data). Endpoints with their own batch limits answer batch_too_large
// themselves.
func DecodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	err := dec.Decode(v)
	if err == nil && dec.More() {
		err = errors.New("unexpected data after the JSON value")
	}
	if err == nil {
		return true
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		WriteError(w, http.StatusRequestEntityTooLarge, CodeBodyTooLarge, "request body is too large")
		return false
	}
	WriteError(w, http.StatusBadRequest, CodeBadRequest, "invalid JSON body: "+err.Error())
	return false
}
