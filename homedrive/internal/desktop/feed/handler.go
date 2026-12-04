package feed

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
)

// Error codes of GET /v1/changes beyond control's.
const codeTooManyWaiters = "too_many_waiters"

// MaxWait is the longest wait a client may ask for (design 6.6.2).
const MaxWait = 25 * time.Second

// changesDoc is the GET /v1/changes response.
type changesDoc struct {
	Epoch string `json:"epoch"`
	// Seq is the cursor to send as since next time: the seq of the last
	// returned record, else the feed position.
	Seq     uint64   `json:"seq"`
	Resync  bool     `json:"resync"`
	Changes []Record `json:"changes"`
}

// Install registers GET /v1/changes, the mount document contribution and the
// seq source on srv, and gives the ticker its VFS views. Call it once, from
// desktop.Deps.ControlSetup's time frame (before srv.Start).
func (f *Feed) Install(srv *control.Server, src Sources) error {
	f.mu.Lock()
	f.epoch, f.metrics, f.done, f.src, f.stateFn = srv.Epoch(), srv.Metrics(), srv.Done(), src, srv.State
	f.mu.Unlock()
	srv.SetSeqSource(f)
	srv.AddContributor(f)
	if err := srv.Handle(http.MethodGet, "/v1/changes", http.HandlerFunc(f.handleChanges)); err != nil {
		return fmt.Errorf("feed: %w", err)
	}
	return nil
}

// Features implements control.MountContributor: the feature tokens of the
// upload states, offered only when a queue source exists.
func (f *Feed) Features() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.src.Queue == nil || f.queueBroken.Load() {
		return nil
	}
	return []string{"upload", "upload_retrying"}
}

// ContributeMount implements control.MountContributor. uploads.retrying
// comes from the snapshot, so it is 0 while the ticker is idle.
func (f *Feed) ContributeMount(doc *control.MountDoc) {
	doc.Uploads.Retrying = f.Queue().Retrying()
}

// handleChanges serves GET /v1/changes?epoch=E&since=N&wait=W.
func (f *Feed) handleChanges(w http.ResponseWriter, r *http.Request) {
	f.metrics.IncCounter("homedrive_desktop_http_requests_total_changes")
	epoch, since, wait, err := parseChangesQuery(r)
	if err != nil {
		control.WriteError(w, http.StatusBadRequest, control.CodeBadRequest, err.Error())
		return
	}
	doc := changesDoc{Epoch: f.epoch, Changes: []Record{}}
	if epoch != f.epoch {
		doc.Seq, doc.Resync = f.ring.Seq(), true
		control.WriteJSON(w, http.StatusOK, doc)
		return
	}
	recs, resync, err := f.Poll(r.Context(), since, wait)
	if errors.Is(err, ErrTooManyWaiters) {
		f.metrics.IncCounter("homedrive_desktop_changes_too_many_waiters_total")
		control.WriteError(w, http.StatusTooManyRequests, codeTooManyWaiters, "too many waiting clients")
		return
	}
	doc.Resync = resync
	switch {
	case resync:
		doc.Seq = f.ring.Seq()
	case len(recs) > 0:
		doc.Changes, doc.Seq = recs, recs[len(recs)-1].Seq
	default:
		doc.Seq = since
	}
	control.WriteJSON(w, http.StatusOK, doc)
}

// parseChangesQuery validates the query: epoch (non-empty) and since (an
// unsigned integer) are required; wait is whole seconds, default 0, and
// values above MaxWait are clamped to it.
func parseChangesQuery(r *http.Request) (epoch string, since uint64, wait time.Duration, err error) {
	q := r.URL.Query()
	if epoch = q.Get("epoch"); epoch == "" {
		return "", 0, 0, errors.New("epoch is required")
	}
	if since, err = strconv.ParseUint(q.Get("since"), 10, 64); err != nil {
		return "", 0, 0, errors.New("since must be an unsigned integer")
	}
	if v := q.Get("wait"); v != "" {
		secs, perr := strconv.ParseUint(v, 10, 32)
		if perr != nil {
			return "", 0, 0, errors.New("wait must be a whole number of seconds")
		}
		wait = min(time.Duration(secs)*time.Second, MaxWait)
	}
	return epoch, since, wait, nil
}
