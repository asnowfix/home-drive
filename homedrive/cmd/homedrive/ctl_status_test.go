package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	httpctl "github.com/asnowfix/home-drive/homedrive/internal/http"
	"github.com/asnowfix/home-drive/homedrive/pkg/homedrive"
)

func ptr(f float64) *float64 { return &f }

// sampleStatus is a deterministic /status document: uploads in every
// window, downloads only in the longer ones (so "no data" shows up).
func sampleStatus() httpctl.StatusInfo {
	return httpctl.StatusInfo{
		State: "running", Version: "v0.1.3", PendingUp: 2, PendingDown: 0,
		LastPush: "2026-11-15T12:20:41Z", LastPull: "2026-11-15T11:58:09Z",
		QuotaUsedPct: 12, Conflicts24h: 1, UptimeSeconds: 16391,
		Throughput: map[string]homedrive.Throughput{
			"1m":  homedrive.NewThroughput(60, 60, 6291456, 0, 3, 0),
			"5m":  homedrive.NewThroughput(300, 300, 31457280, 0, 9, 0),
			"1h":  homedrive.NewThroughput(3600, 3600, 1048576000, 52428800, 40, 2),
			"24h": homedrive.NewThroughput(86400, 16391, 73400320, 125829120, 41, 6),
			"7d":  homedrive.NewThroughput(604800, 16391, 73400320, 125829120, 41, 6),
		},
		BisyncDeleteBlocked: &httpctl.DeleteBlock{
			Planned: 120, Threshold: 50, Reason: "threshold", Since: "2026-11-15T12:00:00Z"},
		LocalRootBlocked: &httpctl.RootBlock{
			Reason: "marker_missing", Since: "2026-11-15T12:10:00Z"},
	}
}

func TestResolveStatusFormat_Cases(t *testing.T) {
	tests := []struct {
		name    string
		flag    string
		tty     bool
		want    string
		wantErr bool
	}{
		{"tty_default_text", "", true, "text", false},
		{"pipe_default_json", "", false, "json", false},
		{"explicit_json_on_tty", "json", true, "json", false},
		{"explicit_text_on_pipe", "text", false, "text", false},
		{"explicit_yaml_on_pipe", "yaml", false, "yaml", false},
		{"explicit_yaml_on_tty", "yaml", true, "yaml", false},
		{"unknown", "xml", true, "", true},
		{"unknown_case_sensitive", "JSON", false, "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveStatusFormat(tc.flag, tc.tty)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Errorf("resolveStatusFormat(%q, %v) = %q, %v; want %q, err=%v",
					tc.flag, tc.tty, got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestIsTerminal_NonFileWriter(t *testing.T) {
	if isTerminal(&bytes.Buffer{}) {
		t.Error("a bytes.Buffer must not be a terminal")
	}
}

func TestWriteStatusJSON_Cases(t *testing.T) {
	tests := []struct {
		name         string
		tty          bool
		wantMultiple bool
	}{
		{"tty_indented", true, true},
		{"pipe_compact", false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := writeStatusJSON(&buf, sampleStatus(), tc.tty); err != nil {
				t.Fatal(err)
			}
			lines := strings.Count(strings.TrimSuffix(buf.String(), "\n"), "\n") + 1
			if (lines > 1) != tc.wantMultiple {
				t.Errorf("lines = %d, wantMultiple = %v", lines, tc.wantMultiple)
			}
			var back httpctl.StatusInfo
			if err := json.Unmarshal(buf.Bytes(), &back); err != nil {
				t.Fatalf("not valid JSON: %v", err)
			}
			if back.Throughput["1m"].RateDownBps != nil {
				t.Error("rate_down_bps of an empty window must stay null")
			}
			if !strings.Contains(buf.String(), `"rate_down_bps":`) {
				t.Error("rate_down_bps key must be present (null), not omitted")
			}
		})
	}
}

func TestWriteStatusYAML_ParsesBack(t *testing.T) {
	var buf bytes.Buffer
	if err := writeStatusYAML(&buf, sampleStatus()); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := yaml.Unmarshal(buf.Bytes(), &m); err != nil {
		t.Fatalf("yaml does not parse back: %v\n%s", err, buf.String())
	}
	if m["state"] != "running" || m["pending_up"] != 2 {
		t.Errorf("state/pending_up = %v/%v", m["state"], m["pending_up"])
	}
	tp, _ := m["throughput"].(map[string]any)
	w1m, _ := tp["1m"].(map[string]any)
	if w1m["window_s"] != 60 || w1m["rate_up_bps"] != 6291456.0/60 {
		t.Errorf("1m = %v", w1m)
	}
	if v, ok := w1m["rate_down_bps"]; !ok || v != nil {
		t.Errorf("rate_down_bps = %v (present=%v), want null", v, ok)
	}
	if strings.Contains(buf.String(), "{") {
		t.Errorf("yaml kept JSON flow style:\n%s", buf.String())
	}
}

// TestCtlStatus_EndToEnd runs `ctl status` against a stub agent and checks
// the document goes to stdout (not the logger) in each format.
func TestCtlStatus_EndToEnd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(sampleStatus())
	}))
	defer srv.Close()
	configPath := writeCtlConfig(t, srv.Listener.Addr().String())

	tests := []struct {
		name    string
		tty     bool
		args    []string
		wantErr bool
		check   func(t *testing.T, out string)
	}{
		{"pipe_defaults_to_json", false, nil, false, func(t *testing.T, out string) {
			if !json.Valid([]byte(out)) || strings.Count(out, "\n") != 1 {
				t.Errorf("want one compact JSON line, got %q", out)
			}
		}},
		{"tty_defaults_to_text", true, nil, false, func(t *testing.T, out string) {
			if !strings.Contains(out, "state: running") || !strings.Contains(out, "WINDOW") {
				t.Errorf("want text, got %q", out)
			}
		}},
		{"yaml_overrides", true, []string{"--format", "yaml"}, false, func(t *testing.T, out string) {
			if !strings.HasPrefix(out, "state: running\n") {
				t.Errorf("want yaml, got %q", out)
			}
		}},
		{"json_on_tty_indented", true, []string{"--format=json"}, false, func(t *testing.T, out string) {
			if !strings.HasPrefix(out, "{\n  \"state\"") {
				t.Errorf("want indented json, got %q", out)
			}
		}},
		{"bad_format", false, []string{"--format", "toml"}, true, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			old := isTerminal
			isTerminal = func(io.Writer) bool { return tc.tty }
			defer func() { isTerminal = old }()

			var stdout bytes.Buffer
			root := newRootCmd(nil)
			root.SetOut(&stdout)
			root.SetArgs(append([]string{"ctl", "--config", configPath, "status"}, tc.args...))
			err := root.ExecuteContext(context.Background())
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.check != nil {
				tc.check(t, stdout.String())
			}
		})
	}
}

// TestCtlStatus_SampleOutput logs the three renderings of the sample
// document (go test -v -run SampleOutput) for the PR description.
func TestCtlStatus_SampleOutput(t *testing.T) {
	for _, f := range []string{formatText, formatJSON, formatYAML} {
		var buf bytes.Buffer
		if err := writeStatus(&buf, sampleStatus(), f, f != formatJSON); err != nil {
			t.Fatal(err)
		}
		t.Logf("--format %s:\n%s", f, buf.String())
	}
}
