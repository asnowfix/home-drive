// ctl_desktop_render.go renders the desktop agent's answers and refusals for
// `homedrive ctl desktop`.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// rawInt reads an integer field of an error body; ok is false if absent.
func (e *apiError) rawInt(key string) (int64, bool) {
	var n int64
	raw, ok := e.Raw[key]
	if !ok || json.Unmarshal(raw, &n) != nil {
		return 0, false
	}
	return n, true
}

// rawString reads a string field of an error body.
func (e *apiError) rawString(key string) string {
	var s string
	if raw, ok := e.Raw[key]; ok {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

// codeHints gives a fallback sentence when the agent sent no "error" text.
var codeHints = map[string]string{
	"not_found":         "a path does not exist on Drive",
	"not_pinned":        "a path is not pinned",
	"invalid_path":      "a path is not valid",
	"sizing_timeout":    "sizing the folder took too long; try again or pin a smaller folder",
	"drive_unreachable": "Google Drive cannot be reached; try again when online",
	"shutting_down":     "the agent is shutting down",
	"starting":          "the agent is still starting; try again in a moment",
	"too_many_pins":     "too many pinned items",
	"batch_too_large":   "too many paths in one request",
	"conflict_retry":    "the pin set changed during the request; try again",
	"body_too_large":    "request body is too large",
}

// renderAPIError turns a refusal into the text shown to the user. For
// pin_limit it is the agent's sentence of design 6.4 followed by the numbers.
func renderAPIError(e *apiError) string {
	msg := e.Msg
	if msg == "" {
		msg = codeHints[e.Code]
	}
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	var b strings.Builder
	switch e.Code {
	case "pin_limit":
		b.WriteString("Not pinned: " + msg)
		writeLimitNumbers(&b, e)
	case "pinned_by_ancestor":
		b.WriteString("Not unpinned: " + msg)
		if a := e.rawString("ancestor"); a != "" {
			fmt.Fprintf(&b, "\n  pinned through: %s (unpin that folder instead)", orRoot(a))
		}
	default:
		b.WriteString(msg)
		if e.Code != "" {
			fmt.Fprintf(&b, " (%s)", e.Code)
		}
	}
	return b.String()
}

// formatPinBytes renders n like the agent's refusal sentence: binary units,
// one decimal below 100 units and none above ("180 GiB", "4.5 GiB"). It
// mirrors pins.FormatBytes so one refusal does not mix styles; switch to
// that function once this branch has the pins package.
func formatPinBytes(n int64) string {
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

func orRoot(p string) string {
	if p == "" {
		return "/"
	}
	return p
}

// writeLimitNumbers appends the pin_limit figures that the agent sent.
func writeLimitNumbers(b *strings.Builder, e *apiError) {
	rows := []struct{ key, label string }{
		{"item_bytes", "this item"},
		{"pinned_bytes_after", "pinned after"},
		{"pin_limit_bytes", "pin limit"},
		{"cap_bytes", "cache size"},
	}
	for _, r := range rows {
		if n, ok := e.rawInt(r.key); ok {
			fmt.Fprintf(b, "\n  %-13s %s (%d bytes)", r.label+":", formatPinBytes(n), n)
		}
	}
}

// mountDoc is the part of GET /v1/mount the text view shows.
type mountDoc struct {
	API        string `json:"api"`
	Version    string `json:"version"`
	State      string `json:"state"`
	MountPoint string `json:"mount_point"`
	Seq        uint64 `json:"seq"`
	Drive      struct {
		Reachable *bool   `json:"reachable"`
		LastError *string `json:"last_error"`
	} `json:"drive"`
	Quota *struct {
		Used  int64 `json:"used_bytes"`
		Total int64 `json:"total_bytes"`
	} `json:"quota"`
	Cache struct {
		Used       int64  `json:"used_bytes"`
		Cap        int64  `json:"cap_bytes"`
		Files      int64  `json:"files"`
		OutOfSpace bool   `json:"out_of_space"`
		Pinned     *int64 `json:"pinned_bytes"`
		PinLimit   *int64 `json:"pin_limit_bytes"`
	} `json:"cache"`
	Uploads struct {
		Queued     int `json:"queued"`
		InProgress int `json:"in_progress"`
		Retrying   int `json:"retrying"`
	} `json:"uploads"`
}

func writeMountText(w io.Writer, m mountDoc) error {
	var b strings.Builder
	fmt.Fprintf(&b, "state:       %s (api %s, agent %s)\n", m.State, m.API, m.Version)
	fmt.Fprintf(&b, "mount point: %s\n", m.MountPoint)
	switch {
	case m.Drive.Reachable == nil:
		b.WriteString("drive:       unknown\n")
	case *m.Drive.Reachable:
		b.WriteString("drive:       reachable\n")
	default:
		b.WriteString("drive:       unreachable\n")
	}
	if m.Quota != nil {
		fmt.Fprintf(&b, "quota:       %s of %s\n", humanBytes(m.Quota.Used), humanBytes(m.Quota.Total))
	}
	fmt.Fprintf(&b, "cache:       %s of %s, %d files", humanBytes(m.Cache.Used), humanBytes(m.Cache.Cap), m.Cache.Files)
	if m.Cache.OutOfSpace {
		b.WriteString(" (out of space)")
	}
	if m.Cache.Pinned == nil || m.Cache.PinLimit == nil {
		b.WriteString("\npinned:      n/a\n")
	} else {
		fmt.Fprintf(&b, "\npinned:      %s of %s limit\n", humanBytes(*m.Cache.Pinned), humanBytes(*m.Cache.PinLimit))
	}
	fmt.Fprintf(&b, "uploads:     %d queued, %d in progress, %d retrying\n",
		m.Uploads.Queued, m.Uploads.InProgress, m.Uploads.Retrying)
	_, err := io.WriteString(w, b.String())
	return err
}

// statusItem is one entry of POST /v1/status.
type statusItem struct {
	Path     string  `json:"path"`
	Pin      *string `json:"pin"`
	PinRoot  *string `json:"pin_root"`
	Cache    *string `json:"cache"`
	Transfer *string `json:"transfer"`
	Issue    *struct {
		Code    string  `json:"code"`
		Tries   *int    `json:"tries"`
		Message *string `json:"message"`
	} `json:"issue"`
	Error string `json:"error"`
}

func valOr(s *string, def string) string {
	if s == nil {
		return def
	}
	return *s
}

// writeStatusItems prints one block per requested path. labels holds the
// paths as the user typed them, in request order.
func writeStatusItems(w io.Writer, labels []string, items []statusItem) error {
	var b strings.Builder
	for i, it := range items {
		label := it.Path
		if i < len(labels) {
			label = labels[i]
		}
		b.WriteString(label + "\n")
		if it.Error != "" {
			fmt.Fprintf(&b, "  error: %s\n", it.Error)
			continue
		}
		pin := valOr(it.Pin, "no")
		if it.Pin != nil && *it.Pin == "inherited" {
			pin += " (from " + orRoot(valOr(it.PinRoot, "")) + ")"
		}
		fmt.Fprintf(&b, "  pinned:   %s\n  cache:    %s\n  transfer: %s\n",
			pin, valOr(it.Cache, "unknown"), valOr(it.Transfer, "unknown"))
		if is := it.Issue; is != nil {
			fmt.Fprintf(&b, "  issue:    %s", is.Code)
			if is.Tries != nil {
				fmt.Fprintf(&b, ", %d tries", *is.Tries)
			}
			if is.Message != nil {
				fmt.Fprintf(&b, ": %s", *is.Message)
			}
			b.WriteString("\n")
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}
