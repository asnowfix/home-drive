package main

import (
	"bytes"
	"strings"
	"testing"

	httpctl "github.com/asnowfix/home-drive/homedrive/internal/http"
	"github.com/asnowfix/home-drive/homedrive/pkg/homedrive"
)

func TestWriteStatusText_Cases(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*httpctl.StatusInfo)
		want    []string
		notWant []string
	}{
		{"full_sample", func(*httpctl.StatusInfo) {}, []string{
			"state: running\n",
			"uptime: 4h33m11s\n",
			"  pending_up: 2\n",
			"  pending_down: 0\n",
			"  push: 2026-11-15T12:20:41Z\n",
			"WINDOW",
			"6.0 MiB",
			"no data",
			"notice: bisync deletions blocked",
			"run `ctl allow-deletes` then `ctl resync`",
			"notice: pulls, pushes and bisync paused: local_root is not the synced tree",
			"marker_missing",
		}, nil},
		{"no_guards_no_notices", func(i *httpctl.StatusInfo) {
			i.BisyncDeleteBlocked, i.LocalRootBlocked = nil, nil
		}, nil, []string{"notice:"}},
		{"never_pushed", func(i *httpctl.StatusInfo) { i.LastPush, i.LastPull = "", "" },
			[]string{"  push: never\n", "  pull: never\n"}, nil},
		{"older_agent_without_throughput", func(i *httpctl.StatusInfo) { i.Throughput = nil },
			[]string{"throughput: not reported by this agent"}, []string{"WINDOW"}},
		{"fresh_start_zero_rates", func(i *httpctl.StatusInfo) {
			i.Throughput = map[string]homedrive.Throughput{
				"1m": homedrive.NewThroughput(60, 0, 0, 0, 0, 0)}
		}, []string{"no data"}, []string{"B/s"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			info := sampleStatus()
			tc.mutate(&info)
			var buf bytes.Buffer
			if err := writeStatusText(&buf, info); err != nil {
				t.Fatal(err)
			}
			out := buf.String()
			for _, w := range tc.want {
				if !strings.Contains(out, w) {
					t.Errorf("missing %q in:\n%s", w, out)
				}
			}
			for _, w := range tc.notWant {
				if strings.Contains(out, w) {
					t.Errorf("unexpected %q in:\n%s", w, out)
				}
			}
		})
	}
}

func TestWriteStatusText_WindowRows(t *testing.T) {
	var buf bytes.Buffer
	if err := writeStatusText(&buf, sampleStatus()); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, line := range strings.Split(buf.String(), "\n") {
		f := strings.Fields(line)
		if len(f) > 0 {
			for _, w := range throughputWindows {
				if f[0] == w && len(f) > 3 {
					order = append(order, w)
				}
			}
		}
	}
	if strings.Join(order, ",") != "1m,5m,1h,24h,7d" {
		t.Errorf("window rows = %v, want 1m,5m,1h,24h,7d", order)
	}
}

func TestHumanBytesAndRate_Cases(t *testing.T) {
	half := 0.5
	big := 1536.0
	tests := []struct {
		got, want string
	}{
		{humanBytes(0), "0 B"},
		{humanBytes(1023), "1023 B"},
		{humanBytes(1024), "1.0 KiB"},
		{humanBytes(5 * 1024 * 1024), "5.0 MiB"},
		{humanBytes(3 << 30), "3.0 GiB"},
		{humanRate(nil), "no data"},
		{humanRate(&half), "0.50 B/s"},
		{humanRate(&big), "1.5 KiB/s"},
	}
	for _, tc := range tests {
		if tc.got != tc.want {
			t.Errorf("got %q, want %q", tc.got, tc.want)
		}
	}
}
