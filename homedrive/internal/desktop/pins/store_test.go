package pins

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestStore_Persists(t *testing.T) {
	dir := t.TempDir()
	s := newSvc(t, newFakeFS(testTree()), 256*gib, func(o *Options) { o.Dir = dir })
	if _, err := s.Pin(context.Background(), []string{"Docs", "note.txt"}); err != nil {
		t.Fatal(err)
	}
	s2 := newSvc(t, newFakeFS(testTree()), 256*gib, func(o *Options) { o.Dir = dir })
	if !reflect.DeepEqual(s2.Roots(), []string{"Docs", "note.txt"}) || s2.PinnedBytes() != s.PinnedBytes() {
		t.Errorf("reloaded roots %v bytes %d, want %v %d", s2.Roots(), s2.PinnedBytes(), s.Roots(), s.PinnedBytes())
	}
	if _, err := s2.Unpin(context.Background(), []string{"Docs"}); err != nil {
		t.Fatal(err)
	}
	s3 := newSvc(t, newFakeFS(nil), 256*gib, func(o *Options) { o.Dir = dir })
	if !reflect.DeepEqual(s3.Roots(), []string{"note.txt"}) {
		t.Errorf("roots after unpin = %v", s3.Roots())
	}
	left, _ := filepath.Glob(filepath.Join(dir, "*.tmp-*"))
	if len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

func TestStore_Load(t *testing.T) {
	tests := []struct {
		name      string
		content   string // "" = no file
		want      []string
		wantAside bool
	}{
		{name: "missing file"},
		{name: "valid", content: `{"version":1,"roots":[{"path":"A","bytes":5},{"path":"B/c","bytes":1}]}`, want: []string{"A", "B/c"}},
		{name: "corrupt moved aside", content: `{"roots": [`, wantAside: true},
		{name: "invalid and nested dropped",
			content: `{"version":1,"roots":[{"path":"../x","bytes":1},{"path":"A","bytes":1},{"path":"A/b","bytes":1},{"path":"C","bytes":-1}]}`,
			want:    []string{"A"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.content != "" {
				if err := os.WriteFile(filepath.Join(dir, storeFile), []byte(tc.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			s := newSvc(t, newFakeFS(nil), gib, func(o *Options) { o.Dir = dir })
			if got := s.Roots(); !reflect.DeepEqual(got, append([]string{}, tc.want...)) && !(len(got) == 0 && len(tc.want) == 0) {
				t.Errorf("roots = %v, want %v", got, tc.want)
			}
			_, err := os.Stat(filepath.Join(dir, storeFile+".corrupt"))
			if (err == nil) != tc.wantAside {
				t.Errorf("corrupt copy present = %v, want %v", err == nil, tc.wantAside)
			}
		})
	}
}

func TestStore_SaveFailureKeepsState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gone") // never created: writes fail
	s := newSvc(t, newFakeFS(testTree()), 256*gib, func(o *Options) { o.Dir = dir })
	if _, err := s.Pin(context.Background(), []string{"Docs"}); err == nil {
		t.Fatal("want a write error")
	}
	if len(s.Roots()) != 0 {
		t.Errorf("roots = %v, want none after a failed save", s.Roots())
	}
}

func TestCleanPath_Cases(t *testing.T) {
	long := "a"
	for i := 1; i < MaxDepth+1; i++ {
		long += "/a"
	}
	tests := []struct {
		in, want string
		ok       bool
	}{
		{"Docs", "Docs", true}, {"Docs/a b/é", "Docs/a b/é", true}, {"Docs//", "Docs", true},
		{"", "", false}, {"/", "", false}, {"/abs", "", false}, {"a//b", "", false}, {"a/./b", "", false},
		{"a/../b", "", false}, {"a\x00b", "", false}, {"a\nb", "", false}, {"\xff", "", false},
		{long, "", false}, {long[:len(long)-2], long[:len(long)-2], true},
	}
	for _, tc := range tests {
		got, err := CleanPath(tc.in)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("CleanPath(%q) = %q, %v", tc.in, got, err)
		}
	}
}
