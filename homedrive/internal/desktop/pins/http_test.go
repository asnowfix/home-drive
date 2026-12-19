package pins

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
)

type okStats struct{}

func (okStats) CacheStats() (control.CacheStats, bool) { return control.CacheStats{}, true }

// startAgent runs a real control server on a Unix socket with the pin
// endpoints registered.
func startAgent(t *testing.T, s *Service) *http.Client {
	t.Helper()
	dir, err := os.MkdirTemp("", "hdpins")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	rt, err := control.Prepare(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	srv, err := control.NewServer(control.Options{
		Runtime: rt, MountPoint: "/m", CacheCapBytes: 256 * gib, StatsTTL: -1, Log: quietLog, Stats: okStats{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterHandlers(srv); err != nil {
		t.Fatal(err)
	}
	srv.SetState(control.StateMounted)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	sock := rt.SocketPath()
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}}}
}

func post(t *testing.T, c *http.Client, path, body string) (int, map[string]any) {
	t.Helper()
	resp, err := c.Post("http://agent"+path, "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("body %q: %v", b, err)
	}
	return resp.StatusCode, m
}

func manyPaths(n int) string {
	ps := make([]string, n)
	for i := range ps {
		ps[i] = `"Docs"`
	}
	b, _ := json.Marshal(map[string]any{"paths": json.RawMessage("[" + strings.Join(ps, ",") + "]")})
	return string(b)
}

func TestHandlers_Pin(t *testing.T) {
	s := newSvc(t, newFakeFS(testTree()), 256*gib, nil)
	c := startAgent(t, s)
	tests := []struct {
		name   string
		body   string
		status int
		code   string
		check  func(t *testing.T, m map[string]any)
	}{
		{name: "ok", body: `{"paths":["Docs"]}`, status: 200, check: func(t *testing.T, m map[string]any) {
			if m["pinned"].([]any)[0] != "Docs" || m["pinned_bytes"].(float64) != float64(10*gib+3*kib) ||
				m["pin_limit_bytes"].(float64) != float64(256*gib*4/5) {
				t.Errorf("body = %v", m)
			}
		}},
		{name: "inherited no-op", body: `{"paths":["Docs/sub"]}`, status: 200},
		{name: "limit", body: `{"paths":["Video","Photos"]}`, status: 409, code: "pin_limit", check: func(t *testing.T, m map[string]any) {
			want := map[string]float64{
				"item_bytes": float64(100 * gib), "pinned_bytes_after": float64(260*gib + 3*kib),
				"pin_limit_bytes": float64(256 * gib * 4 / 5), "cap_bytes": float64(256 * gib),
			}
			for k, v := range want {
				if m[k] != v {
					t.Errorf("%s = %v, want %v", k, m[k], v)
				}
			}
			if m["path"] != "Photos" || !strings.HasPrefix(m["error"].(string), `"Photos" needs 100 GiB. Pinned items would use 260 GiB, above the pin limit of 205 GiB (80% of the 256 GiB cache)`) {
				t.Errorf("path/error = %v / %v", m["path"], m["error"])
			}
		}},
		{name: "not found", body: `{"paths":["Nope"]}`, status: 404, code: "not_found"},
		{name: "invalid path", body: `{"paths":["../x"]}`, status: 400, code: "invalid_path"},
		{name: "empty", body: `{"paths":[]}`, status: 400, code: "bad_request"},
		{name: "bad json", body: `{`, status: 400, code: "bad_request"},
		{name: "101 paths", body: manyPaths(101), status: 413, code: "batch_too_large"},
		{name: "100 paths", body: manyPaths(100), status: 200},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, m := post(t, c, "/v1/pin", tc.body)
			if status != tc.status || (tc.code != "" && m["code"] != tc.code) {
				t.Fatalf("status %d body %v, want %d %s", status, m, tc.status, tc.code)
			}
			if tc.check != nil {
				tc.check(t, m)
			}
		})
	}
}

func TestHandlers_PinDriveErrors(t *testing.T) {
	fsys := newFakeFS(testTree())
	fsys.err = errBoom
	s := newSvc(t, fsys, 256*gib, nil)
	c := startAgent(t, s)
	if status, m := post(t, c, "/v1/pin", `{"paths":["Docs"]}`); status != 503 || m["code"] != "drive_unreachable" {
		t.Errorf("status %d body %v", status, m)
	}
}

func TestHandlers_PinSizingTimeout(t *testing.T) {
	fire := make(chan time.Time)
	fsys := newFakeFS(testTree())
	fsys.hang = true
	s := newSvc(t, fsys, 256*gib, func(o *Options) {
		o.After = func(time.Duration) <-chan time.Time { return fire }
	})
	c := startAgent(t, s)
	go func() { fire <- time.Time{} }()
	if status, m := post(t, c, "/v1/pin", `{"paths":["Docs"]}`); status != 503 || m["code"] != "sizing_timeout" {
		t.Errorf("status %d body %v", status, m)
	}
	if len(s.Roots()) != 0 {
		t.Errorf("roots = %v", s.Roots())
	}
}

func TestHandlers_Unpin(t *testing.T) {
	s := newSvc(t, newFakeFS(testTree()), 256*gib, nil)
	c := startAgent(t, s)
	if status, _ := post(t, c, "/v1/pin", `{"paths":["Docs","Photos"]}`); status != 200 {
		t.Fatal(status)
	}
	tests := []struct {
		name, body string
		status     int
		code       string
		check      func(t *testing.T, m map[string]any)
	}{
		{name: "ancestor", body: `{"paths":["Docs/sub"]}`, status: 409, code: "pinned_by_ancestor", check: func(t *testing.T, m map[string]any) {
			if m["ancestor"] != "Docs" {
				t.Errorf("ancestor = %v", m["ancestor"])
			}
		}},
		{name: "not pinned", body: `{"paths":["Video"]}`, status: 404, code: "not_pinned"},
		{name: "invalid", body: `{"paths":[""]}`, status: 400, code: "invalid_path"},
		{name: "too many", body: manyPaths(101), status: 413, code: "batch_too_large"},
		{name: "ok", body: `{"paths":["Docs"]}`, status: 200, check: func(t *testing.T, m map[string]any) {
			if m["unpinned"].([]any)[0] != "Docs" || m["pinned_bytes"].(float64) != float64(100*gib) {
				t.Errorf("body = %v", m)
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, m := post(t, c, "/v1/unpin", tc.body)
			if status != tc.status || (tc.code != "" && m["code"] != tc.code) {
				t.Fatalf("status %d body %v, want %d %s", status, m, tc.status, tc.code)
			}
			if tc.check != nil {
				tc.check(t, m)
			}
		})
	}
}

func TestHandlers_MountDocument(t *testing.T) {
	s := newSvc(t, newFakeFS(testTree()), 256*gib, nil)
	c := startAgent(t, s)
	post(t, c, "/v1/pin", `{"paths":["Docs"]}`)
	resp, err := c.Get("http://agent/v1/mount")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var doc struct {
		Features []string `json:"features"`
		Cache    struct {
			Pinned *int64 `json:"pinned_bytes"`
			Limit  *int64 `json:"pin_limit_bytes"`
		} `json:"cache"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	if strings.Join(doc.Features, ",") != "download_queued,pin" {
		t.Errorf("features = %v", doc.Features)
	}
	if doc.Cache.Pinned == nil || *doc.Cache.Pinned != 10*gib+3*kib || doc.Cache.Limit == nil || *doc.Cache.Limit != 256*gib*4/5 {
		t.Errorf("cache = %+v", doc.Cache)
	}
}

func TestHandlers_BatchAtTheLimit(t *testing.T) {
	files := map[string]int64{}
	var paths []string
	for i := 0; i < MaxBatch+1; i++ {
		name := fmt.Sprintf("f%03d", i)
		files[name] = 1
		paths = append(paths, name)
	}
	body := func(n int) string {
		b, _ := json.Marshal(map[string]any{"paths": paths[:n]})
		return string(b)
	}
	// A 125-byte cap gives a limit of exactly 100 bytes: 100 one-byte files
	// fit, and the 101st path is refused by the batch limit before any sizing.
	s := newSvc(t, newFakeFS(files), 125, nil)
	c := startAgent(t, s)
	if status, m := post(t, c, "/v1/pin", body(MaxBatch+1)); status != 413 || m["code"] != "batch_too_large" {
		t.Fatalf("101 paths: status %d body %v", status, m)
	}
	if len(s.Roots()) != 0 {
		t.Errorf("roots after a refused batch = %d", len(s.Roots()))
	}
	if status, m := post(t, c, "/v1/pin", body(MaxBatch)); status != 200 || m["pinned_bytes"] != float64(100) {
		t.Fatalf("100 paths at the limit: status %d body %v", status, m)
	}
	// One more byte is over the limit.
	if status, m := post(t, c, "/v1/pin", `{"paths":["f100"]}`); status != 409 || m["code"] != "pin_limit" {
		t.Errorf("past the limit: status %d body %v", status, m)
	}
}

func TestHandlers_ConflictRetry(t *testing.T) {
	s := newSvc(t, newFakeFS(testTree()), 256*gib, nil)
	rec := httptest.NewRecorder()
	s.writeErr(rec, ErrBusy)
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), `"conflict_retry"`) {
		t.Errorf("ErrBusy = %d %s, want 409 conflict_retry", rec.Code, rec.Body.String())
	}
}

func TestHandlers_Pins(t *testing.T) {
	s := newSvc(t, newFakeFS(testTree()), 256*gib, nil)
	c := startAgent(t, s)
	get := func() map[string]any {
		t.Helper()
		resp, err := c.Get("http://agent/v1/pins")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		var m map[string]any
		if resp.StatusCode != 200 || json.Unmarshal(b, &m) != nil {
			t.Fatalf("status %d body %q", resp.StatusCode, b)
		}
		return m
	}
	tests := []struct {
		name  string
		pin   string
		paths string
		total float64
	}{
		{name: "empty", paths: "[]", total: 0},
		{name: "two roots", pin: `{"paths":["Photos","Docs"]}`,
			paths: fmt.Sprintf(`[{"bytes":%d,"path":"Docs"},{"bytes":%d,"path":"Photos"}]`, 10*gib+3*kib, 100*gib),
			total: float64(110*gib + 3*kib)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.pin != "" {
				if status, m := post(t, c, "/v1/pin", tc.pin); status != 200 {
					t.Fatalf("pin: %d %v", status, m)
				}
			}
			m := get()
			got, _ := json.Marshal(m["pins"])
			if string(got) != tc.paths || m["pinned_bytes"] != tc.total || m["pin_limit_bytes"] != float64(256*gib*4/5) {
				t.Errorf("body = %v (pins %s)", m, got)
			}
		})
	}
}
