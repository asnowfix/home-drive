package desktop

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
)

func TestTrashGuard_IsTrashName(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{".Trash", true},
		{".Trash-0", true},
		{".Trash-1004", true},
		{".Trash-", false},
		{".Trash-12a", false},
		{".Trash-1004.bak", false},
		{".Trashy", false},
		{".trash-1004", false},
		{"Trash-1004", false},
		{"", false},
	}
	for _, tc := range tests {
		if got := isTrashName(tc.name); got != tc.want {
			t.Errorf("isTrashName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestTrashGuard_InRootTrash(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{".Trash-1004", true},
		{".Trash-1004/files", true},
		{".Trash-1004/files/a.txt", true},
		{".Trash/1004/info", true},
		{"", false},
		{"docs", false},
		{"docs/.Trash-1004", false}, // only the mount root is guarded
		{"docs/.Trash", false},
		{".Trash-1004x/files", false},
	}
	for _, tc := range tests {
		if got := inRootTrash(tc.path); got != tc.want {
			t.Errorf("inRootTrash(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func remotes(entries rclonefs.DirEntries) []string {
	var out []string
	for _, e := range entries {
		out = append(out, e.Remote())
	}
	slices.Sort(out)
	return out
}

func TestTrashGuard_List(t *testing.T) {
	g, f := newGuard(t)
	f.seed("a.txt", "a", t0)
	f.seed(".Trash-1004/files/old.txt", "x", t0)
	f.seed(".Trash-1004/info/old.txt.trashinfo", "x", t0)
	f.seed(".Trash/1004/files/y", "x", t0)
	f.seed(".Trash-1004x/z.txt", "z", t0)
	f.seed("docs/.Trash-1004/keep.txt", "k", t0)
	f.seed("docs/b.txt", "b", t0)
	ctx := context.Background()

	tests := []struct {
		name    string
		dir     string
		want    []string
		wantErr error
	}{
		{"root hides trash names", "", []string{".Trash-1004x", "a.txt", "docs"}, nil},
		{"nested trash-like name stays", "docs", []string{"docs/.Trash-1004", "docs/b.txt"}, nil},
		{"trash dir is not found", ".Trash-1004", nil, rclonefs.ErrorDirNotFound},
		{"below trash dir is not found", ".Trash-1004/files", nil, rclonefs.ErrorDirNotFound},
		{"legacy .Trash is not found", ".Trash", nil, rclonefs.ErrorDirNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			entries, err := g.List(ctx, tc.dir)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if got := remotes(entries); !slices.Equal(got, tc.want) {
				t.Errorf("entries = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("NewObject under trash is not found", func(t *testing.T) {
		_, err := g.NewObject(ctx, ".Trash-1004/files/old.txt")
		if !errors.Is(err, rclonefs.ErrorObjectNotFound) {
			t.Errorf("err = %v, want ErrorObjectNotFound", err)
		}
	})
	t.Run("the folders on Drive are still there", func(t *testing.T) {
		if f.byName(".Trash-1004/files/old.txt") == nil {
			t.Error("hidden trash content was removed from the remote")
		}
	})
}

func TestTrashGuard_ListR(t *testing.T) {
	g, f := newGuard(t)
	ctx := context.Background()
	f.seed(".Trash-1004/files/old.txt", "x", t0)
	// fakeDriveFs has no ListR: feed the filter the way Drive's batches arrive.
	got := remotes(g.mapEntries(context.Background(), withoutRootTrash(rclonefs.DirEntries{
		rclonefs.NewDir(".Trash-1004", t0), rclonefs.NewDir("docs", t0), rclonefs.NewDir("docs/.Trash-1", t0),
		rclonefs.NewDir(".Trash-1004/files", t0),
	})))
	if want := []string{"docs", "docs/.Trash-1"}; !slices.Equal(got, want) {
		t.Errorf("filtered batch = %v, want %v", got, want)
	}
	if err := g.ListR(ctx, "", nil); !errors.Is(err, rclonefs.ErrorNotImplemented) {
		t.Errorf("ListR on a fake without it = %v", err)
	}
}

// mount2Cause is the first step of rclone's cmd/mount2 translateError (fs.go): the
// innermost error is matched against fs.ErrorPermissionDenied -> EPERM.
func mount2Cause(err error) error {
	_, c := fserrors.Cause(err)
	return c
}

func TestTrashGuard_Refuses(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		op   func(g *GuardFs, f *fakeDriveFs) error
	}{
		{"Mkdir .Trash-uid", func(g *GuardFs, _ *fakeDriveFs) error { return g.Mkdir(ctx, ".Trash-1004") }},
		{"Mkdir .Trash", func(g *GuardFs, _ *fakeDriveFs) error { return g.Mkdir(ctx, ".Trash") }},
		{"Mkdir below trash", func(g *GuardFs, _ *fakeDriveFs) error { return g.Mkdir(ctx, ".Trash-1004/files") }},
		{"Put a file named like trash", func(g *GuardFs, _ *fakeDriveFs) error {
			_, err := g.Put(ctx, strings.NewReader("x"), srcInfo(".Trash-1004", t0))
			return err
		}},
		{"Put below trash", func(g *GuardFs, _ *fakeDriveFs) error {
			_, err := g.Put(ctx, strings.NewReader("x"), srcInfo(".Trash-1004/files/a.txt", t0))
			return err
		}},
		{"Move into trash", func(g *GuardFs, f *fakeDriveFs) error {
			o, err := g.NewObject(ctx, "a.txt")
			if err != nil {
				return err
			}
			_, err = g.Move(ctx, o, ".Trash-1004/files/a.txt")
			return err
		}},
		{"Copy into trash", func(g *GuardFs, f *fakeDriveFs) error {
			o, err := g.NewObject(ctx, "a.txt")
			if err != nil {
				return err
			}
			_, err = g.Copy(ctx, o, ".Trash-1004/files/a.txt")
			return err
		}},
		{"DirMove to trash name", func(g *GuardFs, _ *fakeDriveFs) error {
			return g.DirMove(ctx, g, "docs", ".Trash-1004")
		}},
		{"DirMove below trash", func(g *GuardFs, _ *fakeDriveFs) error {
			return g.DirMove(ctx, g, "docs", ".Trash-1004/files")
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g, f := newGuard(t)
			f.seed("a.txt", "a", t0)
			f.seed("docs/b.txt", "b", t0)
			before := len(f.callLog())
			err := tc.op(g, f)
			if !errors.Is(err, rclonefs.ErrorPermissionDenied) {
				t.Fatalf("err = %v, want fs.ErrorPermissionDenied", err)
			}
			if mount2Cause(err) != rclonefs.ErrorPermissionDenied {
				t.Errorf("mount2 would see %v, not the EPERM sentinel", mount2Cause(err))
			}
			for _, c := range f.callLog()[before:] {
				if strings.Contains(c, ".Trash") {
					t.Errorf("the Drive fs was called: %q", c)
				}
			}
		})
	}
}

func TestTrashGuard_AllowsOtherNames(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		op   func(g *GuardFs) error
		want string
	}{
		{"Mkdir lookalike", func(g *GuardFs) error { return g.Mkdir(ctx, ".Trashy") }, "Mkdir .Trashy"},
		{"Mkdir nested .Trash-uid", func(g *GuardFs) error { return g.Mkdir(ctx, "docs/.Trash-1004") }, "Mkdir docs/.Trash-1004"},
		{"DirMove from trash-like nested", func(g *GuardFs) error { return g.DirMove(ctx, g, "docs", "other") }, "DirMove docs -> other"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g, f := newGuard(t)
			f.seed("docs/b.txt", "b", t0)
			if err := tc.op(g); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(f.callLog(), tc.want) {
				t.Errorf("calls = %v, want %q", f.callLog(), tc.want)
			}
		})
	}
}

// TestTrashGuard_OnRealVFS runs what GLib does (create .Trash-<uid> at the
// root, then files/ and info/ in it) through rclone's real VFS on top of the
// guard, and checks what the kernel-facing layer would get.
func TestTrashGuard_OnRealVFS(t *testing.T) {
	g, f := newGuard(t)
	f.seed("a.txt", "a", t0)
	f.seed(".Trash-1004/files/old.txt", "x", t0) // pre-existing on Drive
	opt := vfsOptions(Spec{CachePoll: 0})
	opt.CacheMode = vfscommon.CacheModeOff
	v := vfs.New(context.Background(), g, opt)
	defer v.Shutdown()

	if err := v.Mkdir(".Trash-1004", 0o700); err == nil || mount2Cause(err) != rclonefs.ErrorPermissionDenied {
		t.Errorf("Mkdir(.Trash-1004) = %v, want the EPERM sentinel", err)
	}
	// The parent is hidden, so the VFS fails the lookup before the guard sees it.
	if err := v.Mkdir(".Trash-1004/files", 0o700); !errors.Is(err, vfs.ENOENT) {
		t.Errorf("Mkdir(.Trash-1004/files) = %v, want ENOENT", err)
	}
	root, err := v.Stat("")
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := root.(*vfs.Dir).ReadDirAll()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		if isTrashName(n.Name()) {
			t.Errorf("root listing shows %q", n.Name())
		}
	}
	if _, err := v.Stat(".Trash-1004"); !errors.Is(err, vfs.ENOENT) {
		t.Errorf("Stat(.Trash-1004) = %v, want ENOENT", err)
	}
}

// A refused Put is what the write-back reports for a file created at a trash
// name: it must reach the IssueTable, or the user never sees why the file
// stays dirty.
func TestTrashGuard_PutRecordsIssue(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		path string
		want bool
	}{
		{"root trash name", ".Trash-1004", true},
		{"below trash", ".Trash-1004/files/a.txt", true},
		{"ordinary name", "notes.txt", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g, _ := newGuard(t)
			_, err := g.Put(ctx, strings.NewReader("x"), srcInfo(tc.path, t0))
			is, ok := g.issues.Lookup(tc.path)
			if !tc.want {
				if ok {
					t.Errorf("an allowed Put left an issue: %+v (err %v)", is, err)
				}
				return
			}
			if !errors.Is(err, rclonefs.ErrorPermissionDenied) {
				t.Fatalf("err = %v, want EPERM sentinel", err)
			}
			if !ok || is.Code != codeUploadFailed || is.Op != "upload" {
				t.Errorf("issue = %+v, %v; want an upload_failed entry", is, ok)
			}
		})
	}
}
