package main

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestFormatPinBytes_Cases(t *testing.T) {
	tests := []struct {
		n    int64
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1536, "1.5 KiB"},
		{4831838208, "4.5 GiB"},
		{193273528320, "180 GiB"},
		{220117811200, "205 GiB"},
		{274877906944, "256 GiB"},
	}
	for _, tt := range tests {
		if got := formatPinBytes(tt.n); got != tt.want {
			t.Errorf("formatPinBytes(%d) = %q, want %q", tt.n, got, tt.want)
		}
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
			[]string{"Not pinned: " + sentence, "this item:    180 GiB (193273528320 bytes)",
				"pinned after: 230 GiB", "pin limit:    205 GiB", "cache size:   256 GiB"}},
		{"pinned_by_ancestor", "unpin", 409,
			`{"error":"\"Photos/a\" is pinned through \"Photos\"; unpin that folder instead","code":"pinned_by_ancestor","ancestor":"Photos"}`,
			[]string{"Not unpinned: ", "pinned through: Photos"}},
		{"too_many_pins", "pin", 409, `{"error":"pins: too many pinned items","code":"too_many_pins"}`,
			[]string{"pins: too many pinned items (too_many_pins)"}},
		{"conflict_retry", "pin", 409,
			`{"error":"the pin set changed during the request; try again","code":"conflict_retry"}`,
			[]string{"try again (conflict_retry)"}},
		{"conflict_retry no text", "pin", 409, `{"code":"conflict_retry"}`, []string{"try again (conflict_retry)"}},
		{"body_too_large", "pin", 413, `{"error":"request body is too large","code":"body_too_large"}`,
			[]string{"request body is too large (body_too_large)"}},
		{"not_found", "pin", 404, `{"error":"Photos does not exist","code":"not_found"}`, []string{"Photos does not exist (not_found)"}},
		{"not_pinned", "unpin", 404, `{"code":"not_pinned"}`, []string{"a path is not pinned (not_pinned)"}},
		{"invalid_path", "pin", 400, `{"error":"bad path","code":"invalid_path"}`, []string{"bad path (invalid_path)"}},
		{"sizing_timeout", "pin", 503,
			`{"error":"sizing the folder took too long; nothing was pinned","code":"sizing_timeout"}`,
			[]string{"took too long; nothing was pinned (sizing_timeout)"}},
		{"drive_unreachable", "pin", 503, `{"code":"drive_unreachable"}`, []string{"cannot be reached; try again when online (drive_unreachable)"}},
		{"shutting_down", "pin", 503, `{"error":"the agent is shutting down","code":"shutting_down"}`,
			[]string{"the agent is shutting down (shutting_down)"}},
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
			var ce *cliError
			if !errors.As(err, &ce) {
				t.Errorf("error is %T, want *cliError so main prints it as plain text", err)
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error missing %q:\n%s", w, err)
				}
			}
		})
	}
}
