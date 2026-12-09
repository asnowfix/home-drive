package status

import (
	"context"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/cacheprobe"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/feed"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/pins"
	httpx "github.com/asnowfix/home-drive/homedrive/internal/http"
)

// Limits and error codes of the endpoint (design 6.6.1-6.6.3).
const (
	// MaxPaths is the largest batch.
	MaxPaths = 500
	// MaxPathBytes is the longest path.
	MaxPathBytes = 4096
	// CacheDeadline bounds the cache reads of one batch.
	CacheDeadline = 2 * time.Second
	// IdleWait bounds the wait for the first ticker step when this request
	// started the ticker from idle.
	IdleWait = 250 * time.Millisecond

	// CodeBatchTooLarge answers a batch of more than MaxPaths paths.
	CodeBatchTooLarge = "batch_too_large"
	// ErrInvalidPath is the error value of an item whose path breaks the rules.
	ErrInvalidPath = "invalid_path"

	featureCache  = "cache"
	featureErrors = "transfer_errors"
	issueRetry    = "upload_retrying"
	issueFailed   = "upload_failed"
)

// PinSource is the pin store and pinner queue (pins.Service).
type PinSource interface {
	PinState(path string) pins.State
	Queued(path string) bool
}

// TransferSource is the change feed's upload snapshot (feed.Feed).
type TransferSource interface {
	Touch() <-chan struct{}
	Queue() *feed.Snapshot
}

// IssueSource is the table of failed transfers (desktop.IssueTable).
type IssueSource interface {
	Issue(path string) (Issue, bool)
}

// CacheSource reads the VFS cache metadata (cacheprobe.Probe).
type CacheSource interface {
	Lookup(rel string) cacheprobe.Info
}

// Options configure a Handler. Every source may be nil: its fields are then
// null in every item, and a nil Cache removes the "cache" feature token.
type Options struct {
	Pins      PinSource
	Transfers TransferSource
	Cache     CacheSource
	Issues    IssueSource
	// Seq gives the change-feed position; nil reads 0.
	Seq control.SeqSource
	// Now drives the cache deadline; nil selects time.Now.
	Now func() time.Time
	// Deadline overrides CacheDeadline (tests).
	Deadline time.Duration
	// After returns a channel that fires after d; nil selects time.After.
	// It bounds the wait for the first tick after idle (tests).
	After func(d time.Duration) <-chan time.Time
}

// Handler serves POST /v1/status.
type Handler struct {
	opt     Options
	epoch   string
	metrics *httpx.Metrics
}

// New returns a Handler.
func New(opt Options) *Handler {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.After == nil {
		opt.After = time.After
	}
	if opt.Deadline <= 0 {
		opt.Deadline = CacheDeadline
	}
	return &Handler{opt: opt}
}

// Install registers POST /v1/status and the mount document contribution on
// srv. Call it before srv.Start.
func (h *Handler) Install(srv *control.Server) error {
	h.epoch, h.metrics = srv.Epoch(), srv.Metrics()
	srv.AddContributor(h)
	return srv.Handle(http.MethodPost, "/v1/status", http.HandlerFunc(h.serve))
}

// Features implements control.MountContributor: "cache" exists only when a
// probe does.
func (h *Handler) Features() []string {
	var f []string
	if h.opt.Cache != nil {
		f = append(f, featureCache)
	}
	if h.opt.Issues != nil {
		f = append(f, featureErrors)
	}
	return f
}

// ContributeMount implements control.MountContributor; it adds no fields.
func (h *Handler) ContributeMount(*control.MountDoc) {}

type request struct {
	Paths []string `json:"paths"` // nil when absent or null
}

type response struct {
	Epoch string `json:"epoch"`
	Seq   uint64 `json:"seq"`
	Items []any  `json:"items"`
}

// Item is one answer. Absent values are null, never "". There is no type
// field (design 6.6.2).
type Item struct {
	Path     string  `json:"path"`
	Pin      *string `json:"pin"`
	PinRoot  *string `json:"pin_root"`
	Cache    *string `json:"cache"`
	Transfer *string `json:"transfer"`
	Issue    *Issue  `json:"issue"`
}

// Issue is the issue object: upload_retrying from the queue snapshot,
// upload_failed and download_failed from the IssueSource.
type Issue struct {
	Code    string  `json:"code"`
	Op      string  `json:"op"`
	Since   *string `json:"since"`
	Tries   int     `json:"tries"`
	Message *string `json:"message"`
}

type errItem struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

func (h *Handler) serve(w http.ResponseWriter, r *http.Request) {
	h.metrics.IncCounter("homedrive_desktop_http_requests_total_status")
	var req request
	if !control.DecodeJSON(w, r, &req) {
		return
	}
	if req.Paths == nil {
		control.WriteError(w, http.StatusBadRequest, control.CodeBadRequest, "paths is required")
		return
	}
	if len(req.Paths) > MaxPaths {
		control.WriteError(w, http.StatusRequestEntityTooLarge, CodeBatchTooLarge, "at most 500 paths per request")
		return
	}
	h.touch(r.Context())
	// seq before any item: a change after this point carries a higher seq,
	// so the client refetches it (the lost-update rule, 6.6.3).
	var seq uint64
	if h.opt.Seq != nil {
		seq = h.opt.Seq.Seq()
	}
	control.WriteJSON(w, http.StatusOK, response{Epoch: h.epoch, Seq: seq, Items: h.items(r.Context(), req.Paths)})
}

// touch records activity. When that started the feed's ticker from idle, it
// waits, for at most IdleWait, for the first step, so the snapshot exists
// when the items are built. Requests while the ticker runs never wait.
func (h *Handler) touch(ctx context.Context) {
	if h.opt.Transfers == nil {
		return
	}
	first := h.opt.Transfers.Touch()
	if first == nil {
		return
	}
	select {
	case <-first:
	case <-h.opt.After(IdleWait):
	case <-ctx.Done():
	}
}

// items answers the paths in request order. After the deadline, or when the
// request ends, the remaining items keep their in-memory fields and get
// cache null; the deadline is never an error.
func (h *Handler) items(ctx context.Context, paths []string) []any {
	out := make([]any, 0, len(paths))
	start := h.opt.Now()
	var snap *feed.Snapshot
	if h.opt.Transfers != nil {
		snap = h.opt.Transfers.Queue()
	}
	for _, p := range paths {
		if !validPath(p) {
			out = append(out, errItem{Path: p, Error: ErrInvalidPath})
			continue
		}
		it := h.memItem(p, snap)
		if h.opt.Cache != nil && ctx.Err() == nil && h.opt.Now().Sub(start) < h.opt.Deadline {
			if s := h.opt.Cache.Lookup(p).State.String(); s != "" {
				it.Cache = &s
			}
		}
		out = append(out, it)
	}
	return out
}

// memItem fills pin, transfer and issue from memory. snap is the one
// snapshot of the whole batch; nil means the feed holds none and transfer is
// unknown (null).
func (h *Handler) memItem(p string, snap *feed.Snapshot) Item {
	it := Item{Path: p}
	if h.opt.Pins != nil {
		it.fillPin(h.opt.Pins.PinState(p))
	}
	var tr feed.Transfer
	if snap != nil {
		tr = snap.TransferOf(p)
		it.fillUpload(tr)
	}
	it.mergeIssue(h.opt.Issues, p, tr)
	if it.Transfer == nil && h.opt.Pins != nil && h.opt.Pins.Queued(p) {
		s := "download_queued"
		it.Transfer = &s
	}
	return it
}

// mergeIssue adds the table's entry for p (design 5.7). An upload_failed entry
// lends its since and message to upload_retrying, and turns an in-flight
// upload into upload_retrying (the table still holds the failure of the
// attempt before): the code and tries stay the queue's. An entry of any other
// code (download_failed) is never merged into an upload issue. An entry that
// meets no upload issue is shown as is.
func (it *Item) mergeIssue(src IssueSource, p string, tr feed.Transfer) {
	if src == nil {
		return
	}
	e, ok := src.Issue(p)
	if !ok {
		return
	}
	switch {
	case it.Issue != nil: // upload_retrying from the snapshot
		if e.Code == issueFailed {
			it.Issue.Since, it.Issue.Message = e.Since, e.Message
		}
	case e.Code == issueFailed && tr.State == feed.TransferUploading:
		e.Code, e.Tries = issueRetry, tr.Tries
		it.Issue = &e
	default:
		it.Issue = &e
	}
}

func (it *Item) fillPin(st pins.State) {
	var s string
	switch st.Kind {
	case pins.PinnedSelf:
		s = "self"
	case pins.PinnedInherited:
		s = "inherited"
		root := st.Root
		it.PinRoot = &root
	default:
		return
	}
	it.Pin = &s
}

func (it *Item) fillUpload(t feed.Transfer) {
	if t.State == feed.TransferNone {
		return
	}
	s := string(t.State)
	it.Transfer = &s
	if t.Retrying {
		it.Issue = &Issue{Code: issueRetry, Op: "upload", Tries: t.Tries}
	}
}

// validPath applies the path rules of design 6.6.1: relative, "/"-separated
// UTF-8, no empty, "." or ".." element, at most 4,096 bytes; "" is the root.
func validPath(p string) bool {
	if p == "" {
		return true
	}
	if len(p) > MaxPathBytes || !utf8.ValidString(p) {
		return false
	}
	for _, el := range strings.Split(p, "/") {
		if el == "" || el == "." || el == ".." {
			return false
		}
	}
	return true
}
