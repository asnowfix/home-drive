package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
)

type httpResult struct {
	code int
	body []byte
	err  error
}

func (r *rig) get(path string) httpResult {
	resp, err := r.client.Get("http://agent" + path)
	if err != nil {
		return httpResult{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return httpResult{code: resp.StatusCode, body: b}
}

func (r *rig) getAsync(path string) <-chan httpResult {
	ch := make(chan httpResult, 1)
	go func() { ch <- r.get(path) }()
	return ch
}

func (r *rig) changes(t *testing.T, query string) (changesDoc, int) {
	t.Helper()
	res := r.get("/v1/changes?" + query)
	if res.err != nil {
		t.Fatal(res.err)
	}
	var doc changesDoc
	if res.code == http.StatusOK {
		if err := json.Unmarshal(res.body, &doc); err != nil {
			t.Fatalf("%v: %s", err, res.body)
		}
	}
	return doc, res.code
}

func TestChanges_BadRequests(t *testing.T) {
	r := newRig(t)
	e := r.srv.Epoch()
	tests := []struct{ name, query string }{
		{"NoQuery", ""},
		{"NoEpoch", "since=0"},
		{"NoSince", "epoch=" + e},
		{"NegativeSince", "epoch=" + e + "&since=-1"},
		{"TextSince", "epoch=" + e + "&since=abc"},
		{"TextWait", "epoch=" + e + "&since=0&wait=soon"},
		{"NegativeWait", "epoch=" + e + "&since=0&wait=-3"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := r.get("/v1/changes?" + tc.query)
			if res.code != http.StatusBadRequest || !strings.Contains(string(res.body), `"code":"bad_request"`) {
				t.Errorf("got %d %s", res.code, res.body)
			}
		})
	}
	if res := r.get("/v1/changes?epoch=" + e + "&since=0"); res.code != http.StatusOK {
		t.Errorf("a valid query without wait: %d %s", res.code, res.body)
	}
}

// TestChanges_Responses covers the answer shapes of design 6.6.4.
func TestChanges_Responses(t *testing.T) {
	r := newRig(t)
	e := r.srv.Epoch()
	r.emitNow("a/b", KindItem)
	r.emitNow("a", KindSubtree)

	doc, code := r.changes(t, "epoch="+e+"&since=0&wait=25")
	if code != 200 || doc.Resync || doc.Epoch != e || doc.Seq != 2 ||
		fmt.Sprint(doc.Changes) != "[{1 a/b item} {2 a subtree}]" {
		t.Fatalf("records after 0: %+v", doc)
	}
	doc, _ = r.changes(t, "epoch="+e+"&since=1&wait=0")
	if len(doc.Changes) != 1 || doc.Changes[0].Seq != 2 {
		t.Errorf("since=1: %+v", doc)
	}
	doc, _ = r.changes(t, "epoch="+e+"&since=2&wait=0")
	if doc.Resync || doc.Seq != 2 || doc.Changes == nil || len(doc.Changes) != 0 {
		t.Errorf("up to date: %+v, want an empty (non-null) list at seq 2", doc)
	}
	// A stale epoch resyncs with no records, whatever the cursor.
	doc, _ = r.changes(t, "epoch=deadbeef&since=0&wait=25")
	if !doc.Resync || len(doc.Changes) != 0 || doc.Epoch != e || doc.Seq != 2 {
		t.Errorf("stale epoch: %+v", doc)
	}
	// A cursor ahead of the ring (a client from before a restart that
	// somehow kept the epoch) resyncs too.
	if doc, _ = r.changes(t, "epoch="+e+"&since=99&wait=0"); !doc.Resync {
		t.Errorf("cursor ahead: %+v", doc)
	}
}

func TestChanges_ResyncOnOverflowAndTruncation(t *testing.T) {
	r := newRig(t)
	e := r.srv.Epoch()
	for i := 0; i < MaxRecords+1; i++ {
		r.f.ring.Push(fmt.Sprintf("d%d/f", i), KindItem)
	}
	doc, _ := r.changes(t, "epoch="+e+"&since=0&wait=0")
	if !doc.Resync || len(doc.Changes) != 0 || doc.Seq != MaxRecords+1 {
		t.Fatalf("overflow: resync=%v n=%d seq=%d", doc.Resync, len(doc.Changes), doc.Seq)
	}
	doc, _ = r.changes(t, "epoch="+e+"&since=1&wait=0")
	if doc.Resync || len(doc.Changes) != MaxResponseRecords || doc.Seq != 1+MaxResponseRecords {
		t.Fatalf("truncated: resync=%v n=%d seq=%d, want %d records and the cursor at the last one",
			doc.Resync, len(doc.Changes), doc.Seq, MaxResponseRecords)
	}
	next, _ := r.changes(t, fmt.Sprintf("epoch=%s&since=%d&wait=0", e, doc.Seq))
	if len(next.Changes) != MaxRecords+1-1-MaxResponseRecords || next.Changes[0].Seq != doc.Seq+1 {
		t.Errorf("second page: n=%d", len(next.Changes))
	}
}

func TestChanges_LongPollWakeAndTimeout(t *testing.T) {
	r := newRig(t)
	e := r.srv.Epoch()

	woke := r.getAsync("/v1/changes?epoch=" + e + "&since=0&wait=25")
	waitFor(t, "waiter", func() bool { return r.f.waiterCount() == 1 })
	r.emitNow("x", KindItem)
	res := <-woke
	var doc changesDoc
	if res.err != nil || json.Unmarshal(res.body, &doc) != nil || len(doc.Changes) != 1 || doc.Changes[0].Path != "x" {
		t.Fatalf("wake-up: %+v %s", res.err, res.body)
	}

	timeout := r.getAsync("/v1/changes?epoch=" + e + "&since=1&wait=25")
	waitFor(t, "waiter", func() bool { return r.f.waiterCount() == 1 })
	r.clk.Advance(MaxWait)
	res = <-timeout
	doc = changesDoc{}
	if res.err != nil || json.Unmarshal(res.body, &doc) != nil || doc.Resync || len(doc.Changes) != 0 || doc.Seq != 1 {
		t.Fatalf("timeout: %v %s", res.err, res.body)
	}

	// wait above the maximum is clamped to 25 s, not rejected.
	clamped := r.getAsync("/v1/changes?epoch=" + e + "&since=1&wait=3600")
	waitFor(t, "waiter", func() bool { return r.f.waiterCount() == 1 })
	r.clk.Advance(MaxWait)
	if res = <-clamped; res.err != nil || res.code != 200 {
		t.Fatalf("clamped wait: %+v", res)
	}
}

func TestChanges_TooManyWaiters(t *testing.T) {
	r := newRig(t)
	e := r.srv.Epoch()
	var held []<-chan httpResult
	for i := 0; i < MaxWaiters; i++ {
		held = append(held, r.getAsync("/v1/changes?epoch="+e+"&since=0&wait=25"))
	}
	waitFor(t, "eight waiters", func() bool { return r.f.waiterCount() == MaxWaiters })
	res := r.get("/v1/changes?epoch=" + e + "&since=0&wait=25")
	if res.code != http.StatusTooManyRequests || !strings.Contains(string(res.body), `"code":"too_many_waiters"`) {
		t.Fatalf("ninth: %d %s", res.code, res.body)
	}
	r.clk.Advance(MaxWait)
	for _, ch := range held {
		if got := <-ch; got.err != nil || got.code != 200 {
			t.Fatalf("held poll: %+v", got)
		}
	}
	m := string(r.get("/metrics").body)
	for _, want := range []string{
		"homedrive_desktop_changes_too_many_waiters_total 1",
		"homedrive_desktop_http_requests_total_changes 9",
		"homedrive_desktop_changes_waiters 0",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics lack %q:\n%s", want, m)
		}
	}
}

func TestChanges_ShutdownReleasesWaitersPromptly(t *testing.T) {
	r := newRig(t)
	e := r.srv.Epoch()
	held := r.getAsync("/v1/changes?epoch=" + e + "&since=0&wait=25")
	waitFor(t, "waiter", func() bool { return r.f.waiterCount() == 1 })
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.srv.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	res := <-held
	if time.Since(start) > 3*time.Second {
		t.Errorf("shutdown waited %v for a long-poll", time.Since(start))
	}
	if res.err == nil && res.code != 200 {
		t.Errorf("held poll: %+v", res)
	}
}

func TestChanges_RingOverflowMetric(t *testing.T) {
	r := newRig(t)
	for i := 0; i < MaxRecords+3; i++ {
		r.f.Emit(fmt.Sprintf("d%d/f", i), KindItem)
		r.clk.Advance(coalesceWindow)
	}
	if m := string(r.get("/metrics").body); !strings.Contains(m, "homedrive_desktop_changes_ring_overflow_total 3") {
		t.Errorf("overflow counter missing:\n%s", m)
	}
}

func TestMountDoc_FeedContribution(t *testing.T) {
	r := newRig(t)
	r.emitNow("a", KindItem)
	r.stats.set(func(s *control.CacheStats) { s.UploadsQueued = 1 })
	r.queue.set([]QueueEntry{{Name: "a", Tries: 2}}, 0)
	r.start(t)

	res := r.get("/v1/mount")
	var doc struct {
		Seq      uint64   `json:"seq"`
		Features []string `json:"features"`
		Uploads  struct {
			Retrying int `json:"retrying"`
		} `json:"uploads"`
	}
	if res.code != 200 || json.Unmarshal(res.body, &doc) != nil {
		t.Fatalf("%d %s", res.code, res.body)
	}
	if doc.Seq < 1 || doc.Seq != r.f.Seq() {
		t.Errorf("seq = %d, feed at %d", doc.Seq, r.f.Seq())
	}
	if fmt.Sprint(doc.Features) != "[upload upload_retrying]" || doc.Uploads.Retrying != 1 {
		t.Errorf("features=%v retrying=%d", doc.Features, doc.Uploads.Retrying)
	}
}
