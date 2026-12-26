package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop"
)

// runTop executes `homedrive <args>` from the root command, with no
// environment (so only --runtime-dir finds an agent), and returns stdout.
func runTop(t *testing.T, args ...string) (string, error) {
	t.Helper()
	old := desktopEnvFunc
	desktopEnvFunc = func() (desktop.Env, error) {
		return desktop.Env{Getenv: func(string) string { return "" }, Home: "/nonexistent"}, nil
	}
	t.Cleanup(func() { desktopEnvFunc = old })
	var out bytes.Buffer
	root := newRootCmd(nil)
	root.SetOut(&out)
	root.SetErr(io.Discard)
	root.SetArgs(args)
	err := root.ExecuteContext(context.Background())
	return out.String(), err
}

const pinsBody = `{"pins":[{"path":"Home/ssh","bytes":9594},{"path":"KeePass","bytes":237771}],` +
	`"pinned_bytes":247365,"pin_limit_bytes":858993459}`

func TestTopPin_ListWithoutArgs(t *testing.T) {
	f := startFakeAgent(t, "/m", "/m", func(w http.ResponseWriter, _ *http.Request) { replyJSON(w, 200, pinsBody) })
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{"pin text", []string{"pin"}, []string{"9.4 KiB  /m/Home/ssh", "232.2 KiB  /m/KeePass", "pinned total: 241.6 KiB of 819.2 MiB limit"}},
		{"unpin text", []string{"unpin"}, []string{"/m/KeePass", "pinned total: 241.6 KiB"}},
		{"json", []string{"pin", "--format", "json"}, []string{`{"pins":[{"path":"Home/ssh"`}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runTop(t, append(tc.args, "--runtime-dir", f.dir)...)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range tc.want {
				if !strings.Contains(out, w) {
					t.Errorf("output missing %q:\n%s", w, out)
				}
			}
		})
	}
	for _, r := range f.requests() {
		if r != "GET /v1/pins " {
			t.Errorf("unexpected request %q", r)
		}
	}
}

func TestTopPin_ListEmptyAndOldAgent(t *testing.T) {
	empty := startFakeAgent(t, "/m", "/m", func(w http.ResponseWriter, _ *http.Request) {
		replyJSON(w, 200, `{"pins":[],"pinned_bytes":0,"pin_limit_bytes":0}`)
	})
	out, err := runTop(t, "pin", "--runtime-dir", empty.dir)
	if err != nil || out != "no pinned folders\npinned total: 0 B\n" {
		t.Errorf("empty: out=%q err=%v", out, err)
	}
	old := startFakeAgent(t, "/m", "/m", func(w http.ResponseWriter, _ *http.Request) {
		replyJSON(w, 404, `{"error":"no such endpoint","code":"not_found"}`)
	})
	_, err = runTop(t, "unpin", "--runtime-dir", old.dir)
	if err == nil || !strings.Contains(err.Error(), "predates GET /v1/pins") {
		t.Errorf("old agent: err=%v", err)
	}
}

func TestTopPin_RelativePaths(t *testing.T) {
	mount := t.TempDir()
	f := startFakeAgent(t, mount, mount, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/pin" {
			replyJSON(w, 200, `{"pinned":["Docs"],"pinned_bytes":1,"pin_limit_bytes":0}`)
			return
		}
		replyJSON(w, 200, `{"items":[]}`)
	})
	t.Chdir(mount)
	if _, err := runTop(t, "pin", "--runtime-dir", f.dir, "Docs"); err != nil {
		t.Fatal(err)
	}
	if _, err := runTop(t, "status", "--runtime-dir", f.dir, "./Docs/../Docs/a.txt", "."); err != nil {
		t.Fatal(err)
	}
	want := []string{`POST /v1/pin {"paths":["Docs"]}`, `POST /v1/status {"paths":["Docs/a.txt",""]}`}
	if got := f.requests(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("requests = %q", got)
	}
	_, err := runTop(t, "pin", "--runtime-dir", f.dir, ".")
	if err == nil || !strings.Contains(err.Error(), "cannot pin the mount root") {
		t.Errorf("pin . at the root: err=%v", err)
	}
}

func TestTopStatus_DesktopSummary(t *testing.T) {
	f := startFakeAgent(t, "/m", "/m", func(w http.ResponseWriter, _ *http.Request) {
		replyJSON(w, 200, `{"api":"v1","state":"mounted","mount_point":"/m","cache":{"files":7}}`)
	})
	out, err := runTop(t, "status", "--runtime-dir", f.dir)
	if err != nil || !strings.Contains(out, "state:       mounted") {
		t.Errorf("out=%q err=%v", out, err)
	}
	if got := f.requests(); len(got) != 1 || got[0] != "GET /v1/mount " {
		t.Errorf("requests = %q", got)
	}
}

func TestTopStatus_NASFallsBackToSyncAgent(t *testing.T) {
	nas := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":"running"}`))
	}))
	defer nas.Close()
	cfg := writeCtlConfig(t, nas.Listener.Addr().String())
	noAgent := t.TempDir()

	out, err := runTop(t, "status", "--runtime-dir", noAgent, "--config", cfg, "--format", "json")
	if err != nil || !strings.HasPrefix(out, `{"state":"running"`) {
		t.Errorf("status: out=%q err=%v", out, err)
	}
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"pin", []string{"pin", "/x"}, "nothing to pin"},
		{"pin list", []string{"pin"}, "`homedrive pin` needs the desktop agent"},
		{"unpin", []string{"unpin", "/x"}, "`homedrive unpin` needs the desktop agent"},
		{"status path", []string{"status", "/x"}, "Without a PATH, `homedrive status` shows the sync agent"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := runTop(t, append(tc.args, "--runtime-dir", noAgent)...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestTopUnpin_CompletesPinnedRoots(t *testing.T) {
	f := startFakeAgent(t, "/m", "/m", func(w http.ResponseWriter, _ *http.Request) { replyJSON(w, 200, pinsBody) })
	out, err := runTop(t, "__complete", "unpin", "--runtime-dir", f.dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "/m/Home/ssh\n/m/KeePass\n") || !strings.Contains(out, ":4") {
		t.Errorf("completion = %q", out)
	}
	out, err = runTop(t, "__complete", "unpin", "--runtime-dir", t.TempDir(), "")
	if err != nil || strings.Contains(out, "/m/") {
		t.Errorf("no agent: out=%q err=%v", out, err)
	}
}
