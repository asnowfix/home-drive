package status

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/cacheprobe"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/feed"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/pins"
)

// fakeSeq counts its reads and tells the fakes below that seq came first.
type fakeSeq struct {
	mu    sync.Mutex
	reads int
	val   uint64
}

func (s *fakeSeq) Seq() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	return s.val
}

func (s *fakeSeq) read() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads > 0
}

type fakePins struct {
	seq    *fakeSeq
	states map[string]pins.State
	queued map[string]bool
	early  bool // an item was built before seq was read
}

func (p *fakePins) PinState(path string) pins.State {
	if !p.seq.read() {
		p.early = true
	}
	return p.states[path]
}

func (p *fakePins) Queued(path string) bool { return p.queued[path] }

type fakeTransfers struct {
	mu        sync.Mutex
	touches   int
	haveSnap  bool
	transfers map[string]feed.Transfer
	first     chan struct{} // returned by Touch: the ticker "just started"
}

func (f *fakeTransfers) Touch() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.touches++
	if f.first == nil {
		return nil
	}
	return f.first
}

func (f *fakeTransfers) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.touches
}

func (f *fakeTransfers) Queue() *feed.Snapshot {
	if !f.haveSnap {
		return nil
	}
	var entries []feed.QueueEntry
	for p, t := range f.transfers {
		if t.State != feed.TransferNone {
			entries = append(entries, feed.QueueEntry{Name: p, Tries: t.Tries, Uploading: t.State == feed.TransferUploading})
		}
	}
	return feed.NewSnapshot(entries, len(entries))
}

type fakeCache struct {
	infos map[string]cacheprobe.State
	reads []string
}

func (c *fakeCache) Lookup(rel string) cacheprobe.Info {
	c.reads = append(c.reads, rel)
	return cacheprobe.Info{State: c.infos[rel]}
}

type rig struct {
	h      *Handler
	seq    *fakeSeq
	pins   *fakePins
	tr     *fakeTransfers
	cache  *fakeCache
	srv    *control.Server
	client *http.Client
}

// newRig starts a control server with the handler installed. mod adjusts the
// options before the handler is built.
func newRig(t *testing.T, mod func(*Options)) *rig {
	t.Helper()
	dir, err := os.MkdirTemp("", "hd") // short: socket paths are length-limited
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	rt, err := control.Prepare(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	r := &rig{seq: &fakeSeq{val: 42}, tr: &fakeTransfers{haveSnap: true, transfers: map[string]feed.Transfer{}},
		cache: &fakeCache{infos: map[string]cacheprobe.State{}}}
	r.pins = &fakePins{seq: r.seq, states: map[string]pins.State{}, queued: map[string]bool{}}
	opt := Options{Pins: r.pins, Transfers: r.tr, Cache: r.cache, Seq: r.seq}
	if mod != nil {
		mod(&opt)
	}
	r.h = New(opt)
	r.srv, err = control.NewServer(control.Options{
		Runtime: rt, MountPoint: "/m", Log: slog.New(slog.NewJSONHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.h.Install(r.srv); err != nil {
		t.Fatal(err)
	}
	r.srv.SetState(control.StateMounted)
	if err := r.srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.srv.Shutdown(context.Background()) })
	sock := rt.SocketPath()
	r.client = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}}}
	return r
}

func (r *rig) post(t *testing.T, body string) (int, []byte) {
	t.Helper()
	resp, err := r.client.Post("http://agent/v1/status", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, b
}

func (r *rig) paths(t *testing.T, paths ...string) (int, map[string]any, []map[string]any) {
	t.Helper()
	if paths == nil {
		paths = []string{}
	}
	body, err := json.Marshal(map[string]any{"paths": paths})
	if err != nil {
		t.Fatal(err)
	}
	code, raw := r.post(t, string(body))
	var doc struct {
		Epoch string
		Seq   float64
		Items []map[string]any
	}
	if code == http.StatusOK {
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%v: %s", err, raw)
		}
	}
	return code, map[string]any{"epoch": doc.Epoch, "seq": doc.Seq}, doc.Items
}

func codeOf(t *testing.T, raw []byte) string {
	t.Helper()
	var e struct{ Code string }
	if err := json.Unmarshal(raw, &e); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return e.Code
}

func TestStatus_ItemFields(t *testing.T) {
	r := newRig(t, nil)
	r.pins.states["Docs"] = pins.State{Kind: pins.PinnedSelf, Root: "Docs"}
	r.pins.states["Docs/a.odt"] = pins.State{Kind: pins.PinnedInherited, Root: "Docs"}
	r.pins.queued["Docs/b.odt"] = true
	r.cache.infos["Docs/a.odt"] = cacheprobe.Partial
	r.cache.infos["Docs/b.odt"] = cacheprobe.Full
	r.cache.infos["c.txt"] = cacheprobe.None
	r.tr.transfers["Docs/a.odt"] = feed.Transfer{State: feed.TransferQueued, Tries: 3, Retrying: true}
	r.tr.transfers["up.txt"] = feed.Transfer{State: feed.TransferUploading, Tries: 1}
	r.tr.transfers["Docs/b.odt"] = feed.Transfer{} // not uploading; the pinner queue answers
	// A file both uploading and in the pinner queue reports the upload.
	r.pins.queued["up.txt"] = true

	code, head, items := r.paths(t, "Docs", "Docs/a.odt", "Docs/b.odt", "c.txt", "up.txt", "")
	if code != 200 {
		t.Fatalf("status %d", code)
	}
	if head["epoch"] != r.srv.Epoch() || head["seq"] != float64(42) {
		t.Errorf("header = %v", head)
	}
	want := []string{
		`{"cache":null,"issue":null,"path":"Docs","pin":"self","pin_root":null,"transfer":null}`,
		`{"cache":"partial","issue":{"code":"upload_retrying","message":null,"op":"upload","since":null,"tries":3},` +
			`"path":"Docs/a.odt","pin":"inherited","pin_root":"Docs","transfer":"upload_queued"}`,
		`{"cache":"full","issue":null,"path":"Docs/b.odt","pin":null,"pin_root":null,"transfer":"download_queued"}`,
		`{"cache":"none","issue":null,"path":"c.txt","pin":null,"pin_root":null,"transfer":null}`,
		`{"cache":null,"issue":null,"path":"up.txt","pin":null,"pin_root":null,"transfer":"uploading"}`,
		`{"cache":null,"issue":null,"path":"","pin":null,"pin_root":null,"transfer":null}`,
	}
	if len(items) != len(want) {
		t.Fatalf("items = %v", items)
	}
	for i, it := range items {
		got, _ := json.Marshal(it) // map keys marshal sorted
		if string(got) != want[i] {
			t.Errorf("item %d:\n got %s\nwant %s", i, got, want[i])
		}
	}
	if r.pins.early {
		t.Error("an item was built before seq was read")
	}
}

func TestStatus_InvalidPaths(t *testing.T) {
	r := newRig(t, nil)
	tests := []struct{ name, path string }{
		{"Absolute", "/etc"},
		{"Dot", "a/./b"},
		{"DotDot", "a/../b"},
		{"Empty element", "a//b"},
		{"Trailing slash", "a/"},
		{"Too long", strings.Repeat("a", MaxPathBytes+1)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, items := r.paths(t, "ok", tc.path, "ok2")
			if len(items) != 3 || items[0]["path"] != "ok" || items[2]["path"] != "ok2" {
				t.Fatalf("request order lost: %v", items)
			}
			if len(items[1]) != 2 || items[1]["error"] != ErrInvalidPath {
				t.Errorf("invalid item = %v, want only path and error", items[1])
			}
		})
	}
	for _, p := range []string{strings.Repeat("a", MaxPathBytes), "a b/ü/é", "..a/.b"} {
		if _, _, items := r.paths(t, p); items[0]["error"] != nil {
			t.Errorf("%q must be valid", p)
		}
	}
	for _, c := range r.cache.reads {
		switch c {
		case "/etc", "a/./b", "a/../b", "a//b", "a/":
			t.Errorf("an invalid path reached the probe: %q", c)
		}
	}
}

func TestStatus_Limits(t *testing.T) {
	r := newRig(t, nil)
	many := func(n int) string {
		return `{"paths":["` + strings.Join(make([]string, n), `","`) + `"]}`
	}
	// Empty-string paths are the root: valid, so n of them is a valid batch.
	tests := []struct {
		name     string
		body     string
		wantCode int
		wantErr  string
	}{
		{"500 paths", many(500), 200, ""},
		{"501 paths", many(501), 413, CodeBatchTooLarge},
		{"Empty list", `{"paths":[]}`, 200, ""},
		{"Missing paths", `{}`, 400, control.CodeBadRequest},
		{"Null paths", `{"paths":null}`, 400, control.CodeBadRequest},
		{"Malformed", `{"paths":`, 400, control.CodeBadRequest},
		{"Wrong type", `{"paths":"a"}`, 400, control.CodeBadRequest},
		{"Empty body", ``, 400, control.CodeBadRequest},
		{"Trailing data", `{"paths":[]} {}`, 400, control.CodeBadRequest},
		{"Over 1 MiB", `{"paths":["` + strings.Repeat("a", 1<<20) + `"]}`, 413, control.CodeBodyTooLarge},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, raw := r.post(t, tc.body)
			if code != tc.wantCode {
				t.Fatalf("status = %d, want %d: %.200s", code, tc.wantCode, raw)
			}
			if tc.wantErr != "" && codeOf(t, raw) != tc.wantErr {
				t.Errorf("code = %s, want %s", codeOf(t, raw), tc.wantErr)
			}
		})
	}
	// Exactly 1 MiB of body is accepted.
	pad := 1<<20 - len(`{"paths":[""],"x":""}`)
	if code, raw := r.post(t, `{"paths":[""],"x":"`+strings.Repeat("a", pad)+`"}`); code != 200 {
		t.Errorf("a body of exactly 1 MiB: %d %.200s", code, raw)
	}
	if code, _ := r.post(t, `{"paths":[""],"x":"`+strings.Repeat("a", pad+1)+`"}`); code != 413 {
		t.Errorf("a body of 1 MiB + 1: %d", code)
	}
	resp, err := r.client.Get("http://agent/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d, want 405", resp.StatusCode)
	}
}

// TestStatus_Deadline: after the deadline the items keep their in-memory
// fields and get cache null, and the answer is still 200.
func TestStatus_Deadline(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	r := newRig(t, func(o *Options) {
		o.Now = func() time.Time { // each reading is 700 ms later
			mu.Lock()
			defer mu.Unlock()
			now = now.Add(700 * time.Millisecond)
			return now
		}
	})
	for _, p := range []string{"a", "b", "c", "d", "e"} {
		r.cache.infos[p] = cacheprobe.Full
		r.pins.states[p] = pins.State{Kind: pins.PinnedSelf, Root: p}
	}
	code, _, items := r.paths(t, "a", "b", "c", "d", "e")
	if code != 200 {
		t.Fatalf("status %d", code)
	}
	var got []string
	for _, it := range items {
		got = append(got, fmt.Sprint(it["cache"], "/", it["pin"]))
	}
	// start = 0.7 s; item k reads the clock at 0.7*(k+2) s: elapsed 0.7, 1.4,
	// 2.1 (past the 2 s deadline): the first two items get the probe.
	if want := "[full/self full/self <nil>/self <nil>/self <nil>/self]"; fmt.Sprint(got) != want {
		t.Errorf("items = %v, want %s", got, want)
	}
	if len(r.cache.reads) != 2 {
		t.Errorf("probe reads = %v, want 2", r.cache.reads)
	}
}

// TestStatus_IdleSnapshot: with no snapshot, transfer is null (unknown) and
// the request still touches the feed; the pinner queue still answers.
func TestStatus_IdleSnapshot(t *testing.T) {
	r := newRig(t, nil)
	r.tr.haveSnap = false
	r.tr.transfers["a"] = feed.Transfer{State: feed.TransferQueued, Tries: 2, Retrying: true}
	r.pins.queued["b"] = true
	_, _, items := r.paths(t, "a", "b")
	if items[0]["transfer"] != nil || items[0]["issue"] != nil {
		t.Errorf("no snapshot: %v", items[0])
	}
	if items[1]["transfer"] != "download_queued" {
		t.Errorf("the pinner queue needs no snapshot: %v", items[1])
	}
	r.paths(t)
	if r.tr.count() != 2 {
		t.Errorf("touches = %d, want one per request", r.tr.count())
	}
	if code, _ := r.post(t, `{`); code != 400 || r.tr.count() != 2 {
		t.Errorf("a rejected request must not touch the feed (touches %d)", r.tr.count())
	}
}

// TestStatus_FirstTickWait: when the touch started the ticker, the handler
// waits for the first step, at most IdleWait (an injected timer, no sleeping).
func TestStatus_FirstTickWait(t *testing.T) {
	t.Run("Step done", func(t *testing.T) {
		first := make(chan struct{})
		waited := make(chan time.Duration, 4)
		r := newRig(t, func(o *Options) {
			o.After = func(d time.Duration) <-chan time.Time {
				waited <- d
				return make(chan time.Time) // never fires
			}
		})
		r.tr.haveSnap = false
		r.tr.first = first
		// The tick publishes the snapshot, then closes the signal; the
		// request is released by the signal, not by the timer.
		go func() {
			r.tr.mu.Lock()
			r.tr.transfers["a"] = feed.Transfer{State: feed.TransferQueued, Tries: 1}
			r.tr.haveSnap = true
			r.tr.mu.Unlock()
			close(first)
		}()
		_, _, items := r.paths(t, "a")
		if items[0]["transfer"] != "upload_queued" {
			t.Errorf("item = %v, want the queued upload after the first step", items[0])
		}
		if len(waited) != 1 || <-waited != IdleWait {
			t.Errorf("want one wait of %v", IdleWait)
		}
	})
	t.Run("Timer fires first", func(t *testing.T) {
		r := newRig(t, func(o *Options) {
			o.After = func(time.Duration) <-chan time.Time {
				c := make(chan time.Time, 1)
				c <- time.Time{}
				return c
			}
		})
		r.tr.haveSnap = false
		r.tr.first = make(chan struct{}) // never closed
		code, _, items := r.paths(t, "a")
		if code != 200 || items[0]["transfer"] != nil {
			t.Errorf("after the bounded wait: %d %v", code, items[0])
		}
	})
	t.Run("Ticker running", func(t *testing.T) {
		r := newRig(t, func(o *Options) {
			o.After = func(time.Duration) <-chan time.Time {
				t.Error("a request must not wait while the ticker runs")
				return nil
			}
		})
		r.paths(t, "a")
	})
}

func TestValidPath_Cases(t *testing.T) {
	tests := []struct {
		name string
		path string
		want bool
	}{
		{"Root", "", true},
		{"Nested", "a/b/c.txt", true},
		{"Dot prefix name", "..a/.b", true},
		{"Invalid UTF-8", "a/\xff", false},
		{"Dot element", "a/./b", false},
		{"Max length", strings.Repeat("a", MaxPathBytes), true},
		{"Over max length", strings.Repeat("a", MaxPathBytes+1), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := validPath(tc.path); got != tc.want {
				t.Errorf("validPath(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

func TestStatus_NilSources(t *testing.T) {
	r := newRig(t, func(o *Options) { *o = Options{} })
	_, head, items := r.paths(t, "a", "bad//x")
	if head["seq"] != float64(0) {
		t.Errorf("seq = %v", head["seq"])
	}
	if len(items) != 2 || items[0]["pin"] != nil || items[0]["cache"] != nil || items[0]["transfer"] != nil {
		t.Errorf("items = %v", items)
	}
	if len(r.h.Features()) != 0 {
		t.Errorf("features = %v, want none", r.h.Features())
	}
}

func TestStatus_FeatureToken(t *testing.T) {
	r := newRig(t, nil)
	if got := fmt.Sprint(r.h.Features()); got != "[cache]" {
		t.Errorf("features = %s", got)
	}
}

// fakeIssues serves a fixed table of issues.
type fakeIssues map[string]Issue

func (f fakeIssues) Issue(p string) (Issue, bool) { i, ok := f[p]; return i, ok }

func TestStatus_IssueMerge(t *testing.T) {
	since, msg := "2026-12-01T09:00:00Z", "drive said no"
	tests := []struct {
		name     string
		transfer feed.Transfer
		issue    Issue
		want     string
	}{
		{"table entry shown as is", feed.Transfer{},
			Issue{Code: "download_failed", Op: "download", Since: &since, Tries: 2, Message: &msg},
			`{"code":"download_failed","message":"drive said no","op":"download","since":"2026-12-01T09:00:00Z","tries":2}`},
		{"a failed upload not in the queue", feed.Transfer{},
			Issue{Code: "upload_failed", Op: "upload", Since: &since, Tries: 1},
			`{"code":"upload_failed","message":null,"op":"upload","since":"2026-12-01T09:00:00Z","tries":1}`},
		{"upload_retrying keeps its code and tries, takes since and message", feed.Transfer{State: feed.TransferQueued, Tries: 5, Retrying: true},
			Issue{Code: "upload_failed", Op: "upload", Since: &since, Tries: 2, Message: &msg},
			`{"code":"upload_retrying","message":"drive said no","op":"upload","since":"2026-12-01T09:00:00Z","tries":5}`},
		{"download_failed lends nothing to upload_retrying", feed.Transfer{State: feed.TransferQueued, Tries: 5, Retrying: true},
			Issue{Code: "download_failed", Op: "download", Since: &since, Tries: 2, Message: &msg},
			`{"code":"upload_retrying","message":null,"op":"upload","since":null,"tries":5}`},
		{"an upload in flight after a failure stays upload_retrying", feed.Transfer{State: feed.TransferUploading, Tries: 3},
			Issue{Code: "upload_failed", Op: "upload", Since: &since, Tries: 2, Message: &msg},
			`{"code":"upload_retrying","message":"drive said no","op":"upload","since":"2026-12-01T09:00:00Z","tries":3}`},
		{"an upload in flight does not hide a download failure", feed.Transfer{State: feed.TransferUploading, Tries: 1},
			Issue{Code: "download_failed", Op: "download", Since: &since, Tries: 2},
			`{"code":"download_failed","message":null,"op":"download","since":"2026-12-01T09:00:00Z","tries":2}`},
		{"queued without retrying: the table is shown as is", feed.Transfer{State: feed.TransferQueued},
			Issue{Code: "upload_failed", Op: "upload", Since: &since, Tries: 2},
			`{"code":"upload_failed","message":null,"op":"upload","since":"2026-12-01T09:00:00Z","tries":2}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, func(o *Options) { o.Issues = fakeIssues{"a": tc.issue} })
			r.tr.transfers["a"] = tc.transfer
			_, _, items := r.paths(t, "a", "b")
			got, _ := json.Marshal(items[0]["issue"])
			if string(got) != tc.want {
				t.Errorf("issue = %s\nwant    %s", got, tc.want)
			}
			if items[1]["issue"] != nil {
				t.Errorf("a path without an entry has issue %v", items[1]["issue"])
			}
		})
	}
}

func TestStatus_IssueFeatureToken(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Issues = fakeIssues{} })
	if got := fmt.Sprint(r.h.Features()); got != "[cache transfer_errors]" {
		t.Errorf("features = %s", got)
	}
}
