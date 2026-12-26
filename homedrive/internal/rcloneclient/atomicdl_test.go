package rcloneclient

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/pathfilter"
)

var (
	oldMtime = time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	newMtime = time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)
)

func md5hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// leftovers lists download temp files in dir.
func leftovers(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var out []string
	for _, e := range ents {
		if pathfilter.IsDownloadTemp(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out
}

// seedOld writes the pre-existing destination every case must preserve.
func seedOld(t *testing.T, dst string) {
	t.Helper()
	if err := os.WriteFile(dst, []byte("old good content"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(dst, oldMtime, oldMtime); err != nil {
		t.Fatal(err)
	}
}

func assertUntouched(t *testing.T, dst string) {
	t.Helper()
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "old good content" {
		t.Errorf("destination = %q, %v; want old content", got, err)
	}
	if info, _ := os.Stat(dst); info == nil || !info.ModTime().Equal(oldMtime) {
		t.Errorf("destination mtime changed: %v", info)
	}
	if l := leftovers(t, filepath.Dir(dst)); len(l) != 0 {
		t.Errorf("temp files left: %v", l)
	}
}

func TestRcloneFS_DownloadFile_Atomic(t *testing.T) {
	tests := []struct {
		name    string
		obj     fakeObject
		wantErr error // nil: success
	}{
		{"success", fakeObject{remote: "a.txt", size: 5, modTime: newMtime, content: "hello"}, nil},
		{"mid-stream failure", fakeObject{remote: "a.txt", size: 5, modTime: newMtime, content: "hello", failAfter: 2}, errFakeStream},
		{"short stream", fakeObject{remote: "a.txt", size: 9, modTime: newMtime, content: "hello"}, ErrDownloadMismatch},
		{"long stream", fakeObject{remote: "a.txt", size: 3, modTime: newMtime, content: "hello"}, ErrDownloadMismatch},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := &RcloneFS{log: slog.Default(), fsObj: &fakeListingFS{byPath: map[string]fakeObject{"a.txt": tc.obj}}}
			dst := filepath.Join(t.TempDir(), "a.txt")
			seedOld(t, dst)

			err := r.DownloadFile(context.Background(), "a.txt", dst)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				assertUntouched(t, dst)
				return
			}
			if err != nil {
				t.Fatalf("DownloadFile: %v", err)
			}
			got, _ := os.ReadFile(dst)
			info, _ := os.Stat(dst)
			if string(got) != "hello" || !info.ModTime().Equal(newMtime) {
				t.Errorf("content=%q mtime=%v", got, info.ModTime())
			}
			if info.Mode().Perm() != 0o640 {
				t.Errorf("mode = %v, want existing 0640 kept", info.Mode().Perm())
			}
			if l := leftovers(t, filepath.Dir(dst)); len(l) != 0 {
				t.Errorf("temp files left: %v", l)
			}
		})
	}
}

func TestRcloneFS_DownloadFile_NewFileMode(t *testing.T) {
	obj := fakeObject{remote: "a.txt", size: 5, modTime: newMtime, content: "hello"}
	r := &RcloneFS{log: slog.Default(), fsObj: &fakeListingFS{byPath: map[string]fakeObject{"a.txt": obj}}}
	dst := filepath.Join(t.TempDir(), "n", "a.txt")
	if err := r.DownloadFile(context.Background(), "a.txt", dst); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(dst); info.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0644", info.Mode().Perm())
	}
}

func TestAtomicWrite_MD5(t *testing.T) {
	tests := []struct {
		name    string
		md5     string
		wantErr bool
	}{
		{"match", md5hex("hello"), false},
		{"match upper case", strings.ToUpper(md5hex("hello")), false},
		{"mismatch", md5hex("other"), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dst := filepath.Join(t.TempDir(), "a.txt")
			seedOld(t, dst)
			err := atomicWrite(dst, downloadSpec{size: 5, md5: tc.md5, mtime: newMtime}, strings.NewReader("hello"))
			if tc.wantErr {
				if !errors.Is(err, ErrDownloadMismatch) {
					t.Fatalf("err = %v, want ErrDownloadMismatch", err)
				}
				assertUntouched(t, dst)
				return
			}
			if err != nil {
				t.Fatalf("atomicWrite: %v", err)
			}
			if got, _ := os.ReadFile(dst); string(got) != "hello" {
				t.Errorf("content = %q", got)
			}
		})
	}
}

func TestAtomicWrite_RenameFails(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "d")
	if err := os.Mkdir(dst, 0o755); err != nil { // a directory cannot be replaced by a file
		t.Fatal(err)
	}
	if err := atomicWrite(dst, downloadSpec{size: -1}, strings.NewReader("x")); err == nil {
		t.Fatal("expected a rename error")
	}
	if l := leftovers(t, dir); len(l) != 0 {
		t.Errorf("temp files left: %v", l)
	}
}

func TestAtomicWrite_TempName(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("x", 250)
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- atomicWrite(filepath.Join(dir, long), downloadSpec{size: -1}, pr) }()
	// While the write is in flight a hidden temp name exists, not the destination.
	if _, err := pw.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	var tmps []string
	for i := 0; i < 200 && len(tmps) == 0; i++ {
		tmps = leftovers(t, dir)
		time.Sleep(5 * time.Millisecond)
	}
	if len(tmps) != 1 || !strings.HasPrefix(tmps[0], ".x") || len(tmps[0]) > 255 {
		t.Errorf("in-flight temp names = %v", tmps)
	}
	if _, err := os.Stat(filepath.Join(dir, long)); err == nil {
		t.Error("destination exists before the rename")
	}
	_ = pw.Close()
	if err := <-done; err != nil {
		t.Fatalf("atomicWrite: %v", err)
	}
}

func TestMemFS_DownloadFile_Atomic(t *testing.T) {
	ctx := context.Background()
	content := "content-of-a.txt"
	tests := []struct {
		name    string
		setup   func(m *MemFS)
		wantErr error
	}{
		{"success", func(m *MemFS) {}, nil},
		{"mid-stream failure", func(m *MemFS) {
			m.SetDownloadReader(func(_ string, r io.Reader) io.Reader {
				return io.MultiReader(io.LimitReader(r, 4), iotest.ErrReader(errFakeStream))
			})
		}, errFakeStream},
		{"size mismatch", func(m *MemFS) {
			m.SeedWithSize("a.txt", newMtime, md5hex(content), 3)
			m.SetVerifyDownloads(true)
		}, ErrDownloadMismatch},
		{"md5 mismatch", func(m *MemFS) {
			m.SeedWithSize("a.txt", newMtime, md5hex("nope"), int64(len(content)))
			m.SetVerifyDownloads(true)
		}, ErrDownloadMismatch},
		{"verified ok", func(m *MemFS) {
			m.SeedWithSize("a.txt", newMtime, md5hex(content), int64(len(content)))
			m.SetVerifyDownloads(true)
		}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := NewMemFS()
			m.Seed("a.txt", newMtime, "x")
			tc.setup(m)
			dst := filepath.Join(t.TempDir(), "a.txt")
			seedOld(t, dst)
			err := m.DownloadFile(ctx, "a.txt", dst)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				assertUntouched(t, dst)
				return
			}
			if err != nil {
				t.Fatalf("DownloadFile: %v", err)
			}
			got, _ := os.ReadFile(dst)
			info, _ := os.Stat(dst)
			if string(got) != content || !info.ModTime().Equal(newMtime) {
				t.Errorf("content=%q mtime=%v", got, info.ModTime())
			}
			if l := leftovers(t, filepath.Dir(dst)); len(l) != 0 {
				t.Errorf("temp files left: %v", l)
			}
		})
	}
}
