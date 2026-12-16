package cacheprobe

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func TestScanDirty_Cases(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux")
	}
	tests := []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"empty tree", nil, nil},
		{"clean only", map[string]string{"a": `{"Size":1,"Dirty":false}`, "d/b": `{"Size":1}`}, nil},
		{"dirty nested", map[string]string{"a": `{"Size":1}`, "d/e/b": `{"Size":1,"Dirty":true}`}, []string{"d/e/b"}},
		{"torn counts as dirty", map[string]string{"a": `{"Size":1,"Dirty":fal`}, []string{"a"}},
		{"empty counts as dirty", map[string]string{"a": ``}, []string{"a"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for rel, body := range tc.files {
				writeMeta(t, root, rel, body)
			}
			got := New(root).ScanDirty()
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("ScanDirty = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestScanDirty_NoRoot(t *testing.T) {
	var nilProbe *Probe
	if got := nilProbe.ScanDirty(); got != nil {
		t.Errorf("nil probe: %v", got)
	}
	if got := New("").ScanDirty(); got != nil {
		t.Errorf("empty root: %v", got)
	}
	if got := New(filepath.Join(t.TempDir(), "missing")).ScanDirty(); got != nil {
		t.Errorf("missing root: %v", got)
	}
}

func TestRecheck_Drains(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux")
	}
	root := t.TempDir()
	writeMeta(t, root, "a", `{"Size":1,"Dirty":true}`)
	writeMeta(t, root, "b", `{"Size":1,"Dirty":true}`)
	p := New(root)
	found := p.ScanDirty()
	if len(found) != 2 {
		t.Fatalf("ScanDirty = %v, want 2 items", found)
	}
	writeMeta(t, root, "a", `{"Size":1,"Dirty":false}`) // uploaded
	if err := os.Remove(filepath.Join(root, "b")); err != nil {
		t.Fatal(err) // evicted or removed
	}
	if got := p.Recheck(found); len(got) != 0 {
		t.Errorf("Recheck = %v, want none", got)
	}
}
