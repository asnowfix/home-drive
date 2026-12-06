package main

import (
	"net/http"
	"strings"
	"testing"
)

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

func TestCtlDesktop_PinRefusesMountRoot(t *testing.T) {
	f := startFakeAgent(t, "/m", "/m", func(w http.ResponseWriter, _ *http.Request) { replyJSON(w, 200, `{}`) })
	for _, verb := range []string{"pin", "unpin"} {
		_, err := runDesktop(t, nil, "--runtime-dir", f.dir, verb, "/m/ok", "/m")
		if err == nil || !strings.Contains(err.Error(), "cannot "+verb+" the mount root") {
			t.Errorf("%s: err = %v", verb, err)
		}
	}
	if got := f.requests(); len(got) != 0 {
		t.Errorf("agent was called: %q", got)
	}
}

func TestCtlDesktop_NullFields(t *testing.T) {
	f := startFakeAgent(t, "/m", "/m", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/mount" {
			replyJSON(w, 200, `{"api":"v1","state":"starting","seq":18446744073709551615,"cache":{"pinned_bytes":null,"pin_limit_bytes":null}}`)
			return
		}
		replyJSON(w, 200, `{"items":[{"path":"a","pin":null,"cache":null,"transfer":null,"issue":null}]}`)
	})
	out, err := runDesktop(t, nil, "--runtime-dir", f.dir, "mount")
	if err != nil || !strings.Contains(out, "pinned:      n/a") {
		t.Errorf("mount out=%q err=%v", out, err)
	}
	out, err = runDesktop(t, nil, "--runtime-dir", f.dir, "status", "/m/a")
	if err != nil || !strings.Contains(out, "transfer: unknown") {
		t.Errorf("status out=%q err=%v", out, err)
	}
}

func TestCtlDesktop_BadFormat(t *testing.T) {
	f := startFakeAgent(t, "/m", "/m", func(w http.ResponseWriter, _ *http.Request) { replyJSON(w, 200, `{}`) })
	_, err := runDesktop(t, nil, "--runtime-dir", f.dir, "--format", "yaml", "mount")
	if err == nil || !strings.Contains(err.Error(), "unknown --format") {
		t.Fatalf("err = %v", err)
	}
}
