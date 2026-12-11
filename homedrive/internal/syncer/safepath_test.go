package syncer

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLocalPathFor_Cases(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	tests := []struct {
		name    string
		rel     string
		wantErr bool
	}{
		{"plain", "a/b.txt", false},
		{"parent", "../x", true},
		{"inner_escape", "a/../../x", true},
		{"inner_dotdot", "a/../b", true},
		{"absolute", "/abs", true},
		{"empty", "", true},
		{"dot", ".", true},
		{"dotdot", "..", true},
		{"nul", "a\x00b", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := localPathFor(root, tt.rel)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !errors.Is(err, ErrUnsafeRemotePath) {
				t.Errorf("err = %v, want ErrUnsafeRemotePath", err)
			}
			if err == nil && got != filepath.Join(root, filepath.FromSlash(tt.rel)) {
				t.Errorf("path = %q", got)
			}
		})
	}
}

// issue #191: a Drive-fed local path must never be, or go through, a symlink.
func TestLocalPathFor_ThroughSymlink_Cases(t *testing.T) {
	skipIfNoSymlinks(t)
	base := t.TempDir()
	root := filepath.Join(base, "root")
	if err := os.MkdirAll(filepath.Join(root, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"dirlink":  "real",
		"filelink": "real/f.txt",
		"dangling": "nowhere",
	} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name    string
		rel     string
		wantErr bool
	}{
		{"under_real_dir", "real/new.txt", false},
		{"missing_dirs", "a/b/c.txt", false},
		{"under_dir_link", "dirlink/new.txt", true},
		{"deep_under_dir_link", "dirlink/x/y/z.txt", true},
		{"is_file_link", "filelink", true},
		{"is_dangling_link", "dangling", true},
		{"under_dangling_link", "dangling/x", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := localPathFor(root, tt.rel)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && (!errors.Is(err, ErrThroughSymlink) || !errors.Is(err, ErrUnsafeRemotePath)) {
				t.Errorf("err = %v, want ErrThroughSymlink wrapping ErrUnsafeRemotePath", err)
			}
		})
	}
}

// issue #166: a symlinked directory inside local_root must never let a
// Drive-derived write or delete escape it, and no symlink is ever pushed.
// Every test below uses temp dirs and the mock RemoteFS only.

// A component that cannot be lstat-ed for a reason other than absence
// (here: an unsearchable parent) cannot be vetted, so it is refused, not
// assumed link-free. A missing component still passes.
func TestRejectSymlinkedPath_LstatError_Refused(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	root := t.TempDir()
	locked := filepath.Join(root, "locked")
	if err := os.MkdirAll(filepath.Join(locked, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	err := rejectSymlinkedPath(root, filepath.Join("locked", "sub", "f.txt"))
	if err == nil {
		t.Error("an unreadable component was assumed link-free")
	}
	if errors.Is(err, ErrThroughSymlink) {
		t.Errorf("err = %v, want a plain check failure, not ErrThroughSymlink", err)
	}
	if err := rejectSymlinkedPath(root, filepath.Join("nope", "f.txt")); err != nil {
		t.Errorf("missing component: err = %v, want nil", err)
	}
}

func TestSymlinkedAncestor_Cases(t *testing.T) {
	root, _ := escapeFixture(t)
	if err := os.MkdirAll(filepath.Join(root, "plain", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		rel  string
		want bool
	}{
		{"top_level_file", "real.txt", false},
		{"under_real_dir", "plain/sub/f.txt", false},
		{"link_itself_is_not_an_ancestor", "link", false},
		{"under_link", "link/f.txt", true},
		{"deep_under_link", "link/a/b/f.txt", true},
		{"missing_dirs", "nope/a/f.txt", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := symlinkedAncestor(root, tt.rel); got != tt.want {
				t.Errorf("symlinkedAncestor(%q) = %v, want %v", tt.rel, got, tt.want)
			}
		})
	}
}
