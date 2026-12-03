package control

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestMount_Document(t *testing.T) {
	srv, c, _ := startServer(t, nil)
	if err := srv.Handle(http.MethodGet, "/v1/mount", http.NotFoundHandler()); err == nil {
		t.Error("duplicate registration must fail")
	}
	code, body := get(t, c, "/v1/mount")
	if code != http.StatusOK {
		t.Fatalf("status = %d: %s", code, body)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	checks := map[string]any{
		"schema": "1.0", "api": "v1", "epoch": srv.Epoch(), "seq": float64(0),
		"ts": "2026-12-03T09:00:00Z", "version": "9.9.9", "state": "mounted",
		"mount_point": "/home/u/HomeDrive", "quota": nil,
	}
	for k, want := range checks {
		if got, ok := m[k]; !ok || got != want {
			t.Errorf("%s = %v (present %v), want %v", k, got, ok, want)
		}
	}
	if f, ok := m["features"].([]any); !ok || len(f) != 0 {
		t.Errorf("features = %v, want []", m["features"])
	}
	if len(srv.Epoch()) != 8 {
		t.Errorf("epoch %q", srv.Epoch())
	}
	cache := m["cache"].(map[string]any)
	if cache["used_bytes"] != float64(10) || cache["cap_bytes"] != float64(1000) || cache["files"] != float64(2) ||
		cache["out_of_space"] != false || cache["pinned_bytes"] != nil || cache["pin_limit_bytes"] != nil {
		t.Errorf("cache = %v", cache)
	}
	up := m["uploads"].(map[string]any)
	if up["queued"] != float64(3) || up["in_progress"] != float64(1) || up["retrying"] != float64(0) {
		t.Errorf("uploads = %v", up)
	}
	drive := m["drive"].(map[string]any)
	if drive["reachable"] != nil || drive["last_ok"] != nil || drive["last_error"] != nil {
		t.Errorf("drive = %v", drive)
	}
}

func TestMount_StatesAndStarting(t *testing.T) {
	tests := []struct {
		name     string
		stats    StatsSource
		state    State
		wantCode int
		wantBody string
	}{
		{"NoStatsSource", nil, StateMounted, 503, CodeStarting},
		{"VFSNotReady", &fakeStats{}, StateMounted, 503, CodeStarting},
		{"StateStarting", &fakeStats{ok: true}, StateStarting, 503, CodeStarting},
		{"Mounted", &fakeStats{ok: true}, StateMounted, 200, `"state":"mounted"`},
		{"Stopping", &fakeStats{ok: true}, StateStopping, 200, `"state":"stopping"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, c, _ := startServer(t, func(o *Options) { o.Stats = tc.stats })
			srv.SetState(tc.state)
			code, body := get(t, c, "/v1/mount")
			if code != tc.wantCode || !strings.Contains(string(body), tc.wantBody) {
				t.Fatalf("got %d %s", code, body)
			}
			if code == 503 && !strings.Contains(string(body), `"error"`) {
				t.Errorf("503 body lacks error: %s", body)
			}
		})
	}
}

func TestMount_ContributorsAndSeq(t *testing.T) {
	srv, c, _ := startServer(t, nil)
	srv.AddContributor(&fakeContrib{feats: []string{"pin", "cache"}, pin: 42})
	srv.AddContributor(&fakeContrib{feats: []string{"cache", "upload"}})
	srv.SetSeqSource(fakeSeq(1042))
	_, body := get(t, c, "/v1/mount")
	var doc MountDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(doc.Features, ","); got != "cache,pin,upload" {
		t.Errorf("features = %q, want merged sorted unique", got)
	}
	if doc.Seq != 1042 || doc.Cache.PinnedBytes == nil {
		t.Errorf("doc = %+v", doc)
	}
}

func TestStatsCache_TTL(t *testing.T) {
	calls := 0
	src := statsFunc(func() (CacheStats, bool) { calls++; return CacheStats{Files: calls}, true })
	now := time.Unix(0, 0)
	srv, c, _ := startServer(t, func(o *Options) {
		o.Stats, o.StatsTTL, o.Now = src, time.Second, func() time.Time { return now }
	})
	get(t, c, "/v1/mount")
	get(t, c, "/v1/mount")
	if calls != 1 {
		t.Fatalf("Stats called %d times inside the TTL, want 1", calls)
	}
	now = now.Add(2 * time.Second)
	get(t, c, "/v1/mount")
	if calls != 2 {
		t.Fatalf("Stats called %d times after the TTL, want 2", calls)
	}
	_ = srv
}

type statsFunc func() (CacheStats, bool)

func (f statsFunc) CacheStats() (CacheStats, bool) { return f() }

func TestRouting_ErrorsAndLimits(t *testing.T) {
	srv, c, _ := startServer(t, nil)
	if err := srv.Handle(http.MethodPost, "/v1/echo", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			WriteError(w, http.StatusRequestEntityTooLarge, CodeBodyTooLarge, "too large")
			return
		}
		WriteJSON(w, http.StatusOK, map[string]string{"ok": "1"})
	})); err != nil {
		t.Fatal(err)
	}
	post := func(path string, n int) (int, string) {
		resp, err := c.Post("http://agent"+path, "application/json", bytes.NewReader(make([]byte, n)))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	tests := []struct {
		name      string
		do        func() (int, string)
		wantCode  int
		wantCode2 string
	}{
		{"UnknownPath", func() (int, string) { b, _ := getBody(c, "/nope"); return b.code, b.body }, 404, CodeNotFound},
		{"WrongMethod", func() (int, string) { return post("/v1/mount", 0) }, 405, CodeMethodNotAllowed},
		{"BodyAtLimit", func() (int, string) { return post("/v1/echo", maxBodyBytes) }, 200, ""},
		{"BodyOverLimit", func() (int, string) { return post("/v1/echo", maxBodyBytes+1) }, 413, CodeBodyTooLarge},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, body := tc.do()
			if code != tc.wantCode {
				t.Fatalf("code = %d (%s), want %d", code, body, tc.wantCode)
			}
			if tc.wantCode2 != "" {
				var e map[string]string
				if err := json.Unmarshal([]byte(body), &e); err != nil || e["code"] != tc.wantCode2 || e["error"] == "" {
					t.Errorf("error body = %s", body)
				}
			}
		})
	}
}

type resp struct {
	code int
	body string
}

func getBody(c *http.Client, path string) (resp, error) {
	r, err := c.Get("http://agent" + path)
	if err != nil {
		return resp{}, err
	}
	defer func() { _ = r.Body.Close() }()
	b, _ := io.ReadAll(r.Body)
	return resp{r.StatusCode, string(b)}, nil
}

func TestHealthzMetrics_Served(t *testing.T) {
	srv, c, _ := startServer(t, nil)
	code, body := get(t, c, "/healthz")
	if code != 200 || !strings.Contains(string(body), `"healthy":true`) {
		t.Errorf("healthz = %d %s", code, body)
	}
	get(t, c, "/v1/mount")
	code, body = get(t, c, "/metrics")
	if code != 200 {
		t.Fatalf("metrics = %d", code)
	}
	for _, want := range []string{
		"homedrive_desktop_cache_used_bytes 10", "homedrive_desktop_cache_cap_bytes 1000",
		"homedrive_desktop_uploads_queued 3", "homedrive_desktop_http_requests_total_mount 1",
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("metrics lack %q:\n%s", want, body)
		}
	}
	srv.SetState(StateStopping)
	if code, _ := get(t, c, "/healthz"); code != http.StatusServiceUnavailable {
		t.Errorf("healthz while stopping = %d, want 503", code)
	}
}

func TestStats_SlowWalkDoesNotBlockRegistration(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	src := statsFunc(func() (CacheStats, bool) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return CacheStats{}, true
	})
	srv, c, _ := startServer(t, func(o *Options) { o.Stats = src })
	go func() { _, _ = c.Get("http://agent/v1/mount") }()
	<-entered
	done := make(chan error, 1)
	go func() { done <- srv.Handle(http.MethodGet, "/v1/other", http.NotFoundHandler()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("route registration blocked behind VFS.Stats")
	}
	close(release)
}
