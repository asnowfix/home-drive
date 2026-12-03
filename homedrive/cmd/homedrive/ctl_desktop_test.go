package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
)

// fakeAgent is a desktop control server on a Unix listener. Socket paths are
// limited to 107 bytes, so the runtime dir is a short os.MkdirTemp dir.
type fakeAgent struct {
	dir  string
	mu   sync.Mutex
	reqs []string // "METHOD path body"
}

// startFakeAgent serves handler on <dir>/control.sock and writes desktop.json
// for the mount at mount (resolved is mount_point_resolved).
func startFakeAgent(t *testing.T, mount, resolved string, h http.HandlerFunc) *fakeAgent {
	t.Helper()
	dir, err := os.MkdirTemp("", "hd")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	f := &fakeAgent{dir: dir}
	sock := filepath.Join(dir, control.SocketName)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.reqs = append(f.reqs, r.Method+" "+r.URL.Path+" "+string(body))
		f.mu.Unlock()
		h(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	disc, _ := json.Marshal(control.Discovery{Schema: "1.0", API: "v1", Socket: sock,
		MountPoint: mount, MountPointResolved: resolved})
	if err := os.WriteFile(filepath.Join(dir, control.DiscoveryName), disc, 0o600); err != nil {
		t.Fatalf("write discovery: %v", err)
	}
	return f
}

func (f *fakeAgent) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reqs...)
}

func replyJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// runDesktop executes `ctl desktop <args>` and returns stdout and the error.
func runDesktop(t *testing.T, env map[string]string, args ...string) (string, error) {
	t.Helper()
	old := desktopEnvFunc
	desktopEnvFunc = func() (desktop.Env, error) {
		return desktop.Env{Getenv: func(k string) string { return env[k] }, Home: "/nonexistent"}, nil
	}
	t.Cleanup(func() { desktopEnvFunc = old })
	var out bytes.Buffer
	cmd := newCtlCmd()
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(append([]string{"desktop"}, args...))
	err := cmd.Execute()
	return out.String(), err
}

func TestToMountRelative_Cases(t *testing.T) {
	roots := []string{"/home/u/HomeDrive", "/data/u/HomeDrive"}
	tests := []struct {
		name, arg, want string
		wantErr         string
	}{
		{name: "file", arg: "/home/u/HomeDrive/Docs/a.odt", want: "Docs/a.odt"},
		{name: "root", arg: "/home/u/HomeDrive", want: ""},
		{name: "root trailing slash", arg: "/home/u/HomeDrive/", want: ""},
		{name: "resolved root", arg: "/data/u/HomeDrive/Photos", want: "Photos"},
		{name: "dot segments cleaned", arg: "/home/u/HomeDrive/a/./b/../c", want: "a/c"},
		{name: "dotdot escapes", arg: "/home/u/HomeDrive/../x", wantErr: "not under"},
		{name: "sibling prefix", arg: "/home/u/HomeDrive2/a", wantErr: "not under"},
		{name: "outside", arg: "/etc/passwd", wantErr: "not under"},
		{name: "relative", arg: "Docs/a", wantErr: "not an absolute path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := toMountRelative(tt.arg, roots...)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("got %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestDesktopRuntimeDir_Precedence(t *testing.T) {
	env := desktop.Env{Home: "/h", Getenv: func(k string) string {
		return map[string]string{"HOMEDRIVE_RUNTIME_DIR": "/from/env", "XDG_RUNTIME_DIR": "/run/user/1"}[k]
	}}
	if got := desktopRuntimeDir("/from/flag", env); got != "/from/flag" {
		t.Errorf("flag: got %q", got)
	}
	if got := desktopRuntimeDir("", env); got != "/from/env" {
		t.Errorf("env: got %q", got)
	}
	env.Getenv = func(k string) string { return map[string]string{"XDG_RUNTIME_DIR": "/run/user/1"}[k] }
	if got := desktopRuntimeDir("", env); got != "/run/user/1/home-drive" {
		t.Errorf("default: got %q", got)
	}
}

func TestCtlDesktop_Discovery(t *testing.T) {
	f := startFakeAgent(t, "/m", "/m", func(w http.ResponseWriter, _ *http.Request) {
		replyJSON(w, 200, `{"api":"v1","state":"mounted","mount_point":"/m"}`)
	})
	tests := []struct {
		name string
		env  map[string]string
		args []string
	}{
		{"flag", nil, []string{"--runtime-dir", f.dir, "mount"}},
		{"env var", map[string]string{"HOMEDRIVE_RUNTIME_DIR": f.dir}, []string{"mount"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runDesktop(t, tt.env, tt.args...)
			if err != nil || !strings.Contains(out, "mounted") {
				t.Fatalf("out=%q err=%v", out, err)
			}
		})
	}
	t.Run("missing discovery file", func(t *testing.T) {
		_, err := runDesktop(t, nil, "--runtime-dir", t.TempDir(), "mount")
		if err == nil || !strings.Contains(err.Error(), "no desktop agent found") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("dead socket", func(t *testing.T) {
		dir, _ := os.MkdirTemp("", "hd")
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		d, _ := json.Marshal(control.Discovery{Socket: filepath.Join(dir, "gone.sock"), MountPoint: "/m"})
		_ = os.WriteFile(filepath.Join(dir, control.DiscoveryName), d, 0o600)
		_, err := runDesktop(t, nil, "--runtime-dir", dir, "mount")
		if err == nil || !strings.Contains(err.Error(), "did not answer") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestCtlDesktop_MountText(t *testing.T) {
	doc := `{"api":"v1","version":"0.3.0","state":"mounted","mount_point":"/m",
	 "drive":{"reachable":true},"quota":{"used_bytes":1073741824,"total_bytes":2147483648},
	 "cache":{"used_bytes":1048576,"cap_bytes":1073741824,"files":7,"pinned_bytes":0,"pin_limit_bytes":858993459},
	 "uploads":{"queued":3,"in_progress":1,"retrying":0}}`
	f := startFakeAgent(t, "/m", "/m", func(w http.ResponseWriter, r *http.Request) { replyJSON(w, 200, doc) })
	out, err := runDesktop(t, nil, "--runtime-dir", f.dir, "mount")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"state:       mounted", "drive:       reachable", "3 queued, 1 in progress", "7 files"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if got := f.requests(); len(got) != 1 || got[0] != "GET /v1/mount " {
		t.Errorf("requests = %q", got)
	}
}

func TestCtlDesktop_StatusConvertsPaths(t *testing.T) {
	f := startFakeAgent(t, "/home/u/HomeDrive", "/data/HomeDrive", func(w http.ResponseWriter, _ *http.Request) {
		replyJSON(w, 200, `{"epoch":"e","seq":1,"items":[
		 {"path":"Docs/a.odt","pin":"inherited","pin_root":"Docs","cache":"partial","transfer":"upload_queued",
		  "issue":{"code":"upload_retrying","op":"upload","tries":3,"message":null}},
		 {"path":"","pin":null,"cache":null,"transfer":null,"issue":null}]}`)
	})
	out, err := runDesktop(t, nil, "--runtime-dir", f.dir, "status", "/home/u/HomeDrive/Docs/a.odt", "/data/HomeDrive")
	if err != nil {
		t.Fatal(err)
	}
	if got := f.requests(); len(got) != 1 || got[0] != `POST /v1/status {"paths":["Docs/a.odt",""]}` {
		t.Errorf("requests = %q", got)
	}
	for _, want := range []string{"/home/u/HomeDrive/Docs/a.odt", "inherited (from Docs)", "upload_retrying, 3 tries", "cache:    unknown"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	jout, err := runDesktop(t, nil, "--runtime-dir", f.dir, "--format", "json", "status", "/home/u/HomeDrive/x")
	if err != nil || !strings.HasPrefix(jout, `{"epoch":"e"`) {
		t.Errorf("json out=%q err=%v", jout, err)
	}
}

func TestCtlDesktop_RefusesOutsidePathsWithoutCalling(t *testing.T) {
	f := startFakeAgent(t, "/home/u/HomeDrive", "/home/u/HomeDrive", func(w http.ResponseWriter, _ *http.Request) {
		replyJSON(w, 200, `{}`)
	})
	for _, verb := range []string{"status", "pin", "unpin"} {
		_, err := runDesktop(t, nil, "--runtime-dir", f.dir, verb, "/home/u/HomeDrive/ok", "/tmp/elsewhere")
		if err == nil || !strings.Contains(err.Error(), "not under the HomeDrive mount /home/u/HomeDrive") {
			t.Errorf("%s: err = %v", verb, err)
		}
	}
	if got := f.requests(); len(got) != 0 {
		t.Errorf("agent was called: %q", got)
	}
}

func TestCtlDesktop_PinUnpin(t *testing.T) {
	f := startFakeAgent(t, "/m", "/m", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/pin" {
			replyJSON(w, 200, `{"pinned":["Photos"],"pinned_bytes":1073741824,"pin_limit_bytes":2147483648}`)
			return
		}
		replyJSON(w, 200, `{"unpinned":["Photos"],"pinned_bytes":0}`)
	})
	out, err := runDesktop(t, nil, "--runtime-dir", f.dir, "pin", "/m/Photos")
	if err != nil || !strings.Contains(out, "pinned: /m/Photos") || !strings.Contains(out, "1.0 GiB of 2.0 GiB limit") {
		t.Errorf("pin out=%q err=%v", out, err)
	}
	out, err = runDesktop(t, nil, "--runtime-dir", f.dir, "unpin", "/m/Photos")
	if err != nil || !strings.Contains(out, "unpinned: /m/Photos") {
		t.Errorf("unpin out=%q err=%v", out, err)
	}
	want := []string{`POST /v1/pin {"paths":["Photos"]}`, `POST /v1/unpin {"paths":["Photos"]}`}
	if got := f.requests(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("requests = %q", got)
	}
}

func TestCtlDesktop_ErrorRendering(t *testing.T) {
	const sentence = `"Photos" needs 180 GiB. Pinned items would use 230 GiB, above the pin limit of 205 GiB (80% of the 256 GiB cache).`
	tests := []struct {
		name   string
		verb   string
		status int
		body   string
		want   []string
	}{
		{"pin_limit", "pin", 409,
			`{"error":"` + strings.ReplaceAll(sentence, `"`, `\"`) + `","code":"pin_limit","path":"Photos",` +
				`"item_bytes":193273528320,"pinned_bytes_after":246960619520,"pin_limit_bytes":220117811200,"cap_bytes":274877906944}`,
			[]string{"Not pinned: " + sentence, "this item:    180.0 GiB (193273528320 bytes)",
				"pinned after: 230.0 GiB", "pin limit:    205.0 GiB", "cache size:   256.0 GiB"}},
		{"pinned_by_ancestor", "unpin", 409,
			`{"error":"covered by a pin","code":"pinned_by_ancestor","ancestor":"Photos"}`,
			[]string{"Not unpinned: covered by a pin", "pinned through: Photos"}},
		{"too_many_pins", "pin", 409, `{"error":"limit of 1000 pins reached","code":"too_many_pins"}`,
			[]string{"limit of 1000 pins reached (too_many_pins)"}},
		{"not_found", "pin", 404, `{"error":"no such path","code":"not_found"}`, []string{"no such path (not_found)"}},
		{"not_pinned", "unpin", 404, `{"code":"not_pinned"}`, []string{"a path is not pinned (not_pinned)"}},
		{"invalid_path", "pin", 400, `{"error":"bad path","code":"invalid_path"}`, []string{"bad path (invalid_path)"}},
		{"sizing_timeout", "pin", 503, `{"code":"sizing_timeout"}`, []string{"took too long; try again or pin a smaller folder (sizing_timeout)"}},
		{"drive_unreachable", "pin", 503, `{"code":"drive_unreachable"}`, []string{"cannot be reached; try again when online (drive_unreachable)"}},
		{"shutting_down", "pin", 503, `{"code":"shutting_down"}`, []string{"shutting down (shutting_down)"}},
		{"non-json body", "pin", 502, `oops`, []string{"Bad Gateway"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := startFakeAgent(t, "/m", "/m", func(w http.ResponseWriter, _ *http.Request) {
				replyJSON(w, tt.status, tt.body)
			})
			_, err := runDesktop(t, nil, "--runtime-dir", f.dir, tt.verb, "/m/Photos")
			if err == nil {
				t.Fatal("want error")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error missing %q:\n%s", w, err)
				}
			}
		})
	}
}

func TestCtlDesktop_BadFormat(t *testing.T) {
	f := startFakeAgent(t, "/m", "/m", func(w http.ResponseWriter, _ *http.Request) { replyJSON(w, 200, `{}`) })
	_, err := runDesktop(t, nil, "--runtime-dir", f.dir, "--format", "yaml", "mount")
	if err == nil || !strings.Contains(err.Error(), "unknown --format") {
		t.Fatalf("err = %v", err)
	}
}
