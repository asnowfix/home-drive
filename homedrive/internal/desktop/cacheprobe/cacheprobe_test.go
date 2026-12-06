package cacheprobe

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeMeta(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestProbe_Cases(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux")
	}
	huge := `{"Size":10,"Rs":[` + strings.Repeat(`{"Pos":0,"Size":1},`, 5000) + `{"Pos":0,"Size":1}]}`
	tests := []struct {
		name, rel, content string
		want               State
	}{
		{"full", "a/f", `{"Size":10,"ATime":"2026-12-03T09:00:00Z","Rs":[{"Pos":0,"Size":10}]}`, Full},
		{"full by two merged ranges", "a/f", `{"Size":10,"Rs":[{"Pos":0,"Size":4},{"Pos":3,"Size":7}]}`, Full},
		{"partial prefix", "a/f", `{"Size":10,"Rs":[{"Pos":0,"Size":4}]}`, Partial},
		{"partial hole", "a/f", `{"Size":10,"Rs":[{"Pos":0,"Size":4},{"Pos":5,"Size":5}]}`, Partial},
		{"partial no start", "a/f", `{"Size":10,"Rs":[{"Pos":2,"Size":8}]}`, Partial},
		{"metadata without range", "a/f", `{"Size":10,"Rs":null}`, Partial},
		{"empty file is full", "a/f", `{"Size":0,"Rs":null}`, Full},
		{"torn", "a/f", `{"Size":10,"Rs":[{"Pos":0,`, Unknown},
		{"empty metadata", "a/f", ``, Unknown},
		{"not json", "a/f", `garbage`, Unknown},
		{"negative size", "a/f", `{"Size":-1}`, Unknown},
		{"negative range", "a/f", `{"Size":1,"Rs":[{"Pos":-1,"Size":3}]}`, Unknown},
		{"over the size bound", "a/f", huge, Unknown},
		{"no file", "a/missing", ``, None},
		{"directory", "a", ``, Unknown},
		{"control character", "a/f\x01", `{"Size":0}`, Unknown},
		{"dot element", "a/./f", `{"Size":0}`, Unknown},
		{"dotdot element", "a/../f", `{"Size":0}`, Unknown},
		{"invalid utf-8", "a/\xff", `{"Size":0}`, Unknown},
		{"quote rune", "a/‛f", `{"Size":0}`, Unknown},
		{"fullwidth slash", "a/x／y", `{"Size":0}`, Unknown},
		{"empty path", "", ``, Unknown},
		{"non-ASCII name is fine", "a/é", `{"Size":2,"Rs":[{"Pos":0,"Size":2}]}`, Full},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeMeta(t, root, "a/f", tc.content)
			if tc.rel == "a/é" {
				writeMeta(t, root, tc.rel, tc.content)
			}
			if got := New(root).Probe(tc.rel); got != tc.want {
				t.Errorf("Probe(%q) = %q, want %q", tc.rel, got, tc.want)
			}
		})
	}
}

func TestProbe_SymlinkAndNil(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux")
	}
	root := t.TempDir()
	writeMeta(t, root, "real", `{"Size":0}`)
	if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "link")); err != nil {
		t.Skip("symlinks unavailable")
	}
	if got := New(root).Probe("link"); got != Unknown {
		t.Errorf("symlink = %q, want unknown (O_NOFOLLOW)", got)
	}
	if got := (*Probe)(nil).Probe("x"); got != Unknown {
		t.Errorf("nil probe = %q", got)
	}
	if got := New("").Probe("x"); got != Unknown {
		t.Errorf("empty root = %q", got)
	}
}

func TestLookup_SizeAndATime(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux")
	}
	root := t.TempDir()
	writeMeta(t, root, "f", `{"Size":7,"ATime":"2026-12-03T09:00:00Z","Rs":[{"Pos":0,"Size":7}]}`)
	in := New(root).Lookup("f")
	if in.State != Full || in.Size != 7 || in.ATime.Year() != 2026 {
		t.Errorf("Lookup = %+v", in)
	}
}

func TestLookup_FingerprintAndDirty(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux")
	}
	tests := []struct {
		name, content string
		wantFP        string
		wantDirty     bool
		wantUnknown   bool
	}{
		{"clean with fingerprint", `{"Size":7,"Fingerprint":"7,2026-12-03,abc","Dirty":false}`, "7,2026-12-03,abc", false, false},
		{"dirty keeps fingerprint", `{"Size":7,"Fingerprint":"7,2026-12-03,abc","Dirty":true}`, "7,2026-12-03,abc", true, false},
		{"dirty without fingerprint", `{"Size":0,"Dirty":true}`, "", true, false},
		{"keys absent", `{"Size":7}`, "", false, false},
		{"malformed JSON", `{"Dirty":true,"Fingerprint":`, "", false, true},
		{"wrong type", `{"Dirty":"yes"}`, "", false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeMeta(t, root, "f", tc.content)
			in := New(root).Lookup("f")
			if (in.State == Unknown) != tc.wantUnknown {
				t.Errorf("State = %q, want unknown %v", in.State, tc.wantUnknown)
			}
			if in.Fingerprint != tc.wantFP || in.Dirty != tc.wantDirty {
				t.Errorf("Lookup = %+v, want fingerprint %q dirty %v", in, tc.wantFP, tc.wantDirty)
			}
		})
	}
}

func TestState_String(t *testing.T) {
	for s, w := range map[State]string{Unknown: "", None: "none", Partial: "partial", Full: "full"} {
		if s.String() != w {
			t.Errorf("%d = %q, want %q", s, s.String(), w)
		}
	}
}
