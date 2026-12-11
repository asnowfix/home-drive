package desktop

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
)

func newLinkGuard(t *testing.T, d *linkDrive, bounded bool) *GuardFs {
	t.Helper()
	if bounded {
		return NewGuardFs(context.Background(), d, withBounds(remoteOptions{CallTimeout: time.Minute}))
	}
	return NewGuardFs(context.Background(), d)
}

// shownNames lists dir through g and returns the names, sorted.
func shownNames(t *testing.T, g *GuardFs, dir string) []string {
	t.Helper()
	entries, err := g.List(context.Background(), dir)
	if err != nil {
		t.Fatalf("List(%q): %v", dir, err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Remote())
	}
	sort.Strings(out)
	return out
}

func TestWithLinkExport_Cases(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"drive root", "gdrive:", "gdrive,export_formats=link.html:"},
		{"drive folder", "gdrive:Documents/Work", "gdrive,export_formats=link.html:Documents/Work"},
		{"existing options", "gdrive,scope=drive:", "gdrive,scope=drive,export_formats=link.html:"},
		{"user set export_formats", "gdrive,export_formats=docx:", "gdrive,export_formats=docx:"},
		{"on the fly backend", ":local:/tmp", ":local:/tmp"},
		{"local path", "/tmp/x", "/tmp/x"},
		{"relative path", "dir/sub", "dir/sub"},
		{"no colon", "local", "local"},
		{"path with colon", "/tmp/a:b", "/tmp/a:b"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := withLinkExport(c.in); got != c.want {
				t.Errorf("withLinkExport(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestSuffixForURL_Cases(t *testing.T) {
	cases := []struct{ url, want string }{
		{"https://docs.google.com/document/d/abc/edit?usp=drivesdk", ".gdoc.html"},
		{"https://docs.google.com/spreadsheets/d/abc/edit", ".gsheet.html"},
		{"https://docs.google.com/presentation/d/abc/edit", ".gslides.html"},
		{"https://docs.google.com/drawings/d/abc/edit", ".gdraw.html"},
		{"https://docs.google.com/forms/d/abc/edit", ".gform.html"},
		{"https://sites.google.com/d/abc/edit", ".gsite.html"},
		{"https://www.google.com/maps/d/edit?mid=abc", ".gmap.html"},
		{"https://script.google.com/d/abc/edit", ".glink.html"},
		{"https://docs.google.com/videos/d/abc/edit", ".glink.html"},
		{"https://docs.google.com/", ".glink.html"},
		{"https://www.google.com/search?q=x", ".glink.html"},
		{"::not a url", ".glink.html"},
		{"", ".glink.html"},
	}
	for _, c := range cases {
		if got := suffixForURL(c.url); got != c.want {
			t.Errorf("suffixForURL(%q) = %q, want %q", c.url, got, c.want)
		}
	}
}

func TestGuardFsList_GoogleFilesShownBySuffix(t *testing.T) {
	d := newLinkDrive()
	for name, typ := range map[string]string{
		"Mercer": "document", "Budget": "spreadsheet", "Talk": "presentation", "Sketch": "drawing",
		"Survey": "form", "Site": "site", "Trip": "map", "Macro": "script",
	} {
		d.addGoogle("dir/"+name, typ)
	}
	d.addFile("dir/notes.txt", "hello")
	for _, bounded := range []bool{false, true} {
		g := newLinkGuard(t, d, bounded)
		want := []string{
			"dir/Budget.gsheet.html", "dir/Macro.glink.html", "dir/Mercer.gdoc.html", "dir/Sketch.gdraw.html",
			"dir/Site.gsite.html", "dir/Survey.gform.html", "dir/Talk.gslides.html", "dir/Trip.gmap.html", "dir/notes.txt",
		}
		sort.Strings(want)
		if got := shownNames(t, g, "dir"); !reflect.DeepEqual(got, want) {
			t.Errorf("bounded=%v: listing = %v, want %v", bounded, got, want)
		}
	}
}

// TestGuardFsList_SizeIsContentLength is the defect of #302: a Google file
// must have the size of what a read returns, and the same one on every
// listing and lookup (the pinner compares the cached size with the listed
// one, so an unstable size would make it read the file on every pass).
func TestGuardFsList_SizeIsContentLength(t *testing.T) {
	ctx := context.Background()
	d := newLinkDrive()
	d.addGoogle("Mercer", "document")
	g := newLinkGuard(t, d, true)
	var sizes []int64
	var body []byte
	for i := 0; i < 2; i++ {
		entries, err := g.List(ctx, "")
		if err != nil || len(entries) != 1 {
			t.Fatalf("List: %v, %d entries", err, len(entries))
		}
		o := entries[0].(rclonefs.Object)
		sizes = append(sizes, o.Size())
		rc, err := o.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		body, _ = io.ReadAll(rc)
		_ = rc.Close()
	}
	o, err := g.NewObject(ctx, "Mercer.gdoc.html")
	if err != nil {
		t.Fatal(err)
	}
	sizes = append(sizes, o.Size())
	for _, s := range sizes {
		if s <= 0 || s != int64(len(body)) {
			t.Fatalf("sizes %v, content is %d bytes", sizes, len(body))
		}
	}
	if !bytes.Contains(body, []byte("refresh")) || !bytes.Contains(body, []byte("docs.google.com/document/")) {
		t.Errorf("content is not the redirect: %q", body)
	}
	if !o.ModTime(ctx).Equal(linkTestTime) {
		t.Errorf("ModTime = %v, want the Google file's modified time", o.ModTime(ctx))
	}
}

func TestGuardFsNewObject_Cases(t *testing.T) {
	d := newLinkDrive()
	d.addGoogle("dir/Mercer", "document")
	d.addFile("dir/real.txt", "x")
	d.addFile("dir/odd.link.html", "<html>mine</html>")
	g := newLinkGuard(t, d, true)
	cases := []struct {
		name, remote string
		want         string // shown name, or "" for not found
	}{
		{"google by its suffix", "dir/Mercer.gdoc.html", "dir/Mercer.gdoc.html"},
		{"wrong type suffix", "dir/Mercer.gsheet.html", ""},
		{"generic suffix of a document", "dir/Mercer.glink.html", ""},
		{"backend name of a google file", "dir/Mercer.link.html", "dir/Mercer.link.html"},
		{"missing google file", "dir/Nope.gdoc.html", ""},
		{"ordinary file", "dir/real.txt", "dir/real.txt"},
		{"ordinary file named .link.html", "dir/odd.link.html", "dir/odd.link.html"},
		{"export name of the doc", "dir/Mercer", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o, err := g.NewObject(context.Background(), c.remote)
			if c.want == "" {
				if !errors.Is(err, rclonefs.ErrorObjectNotFound) {
					t.Fatalf("NewObject(%q) = %v, %v; want not found", c.remote, o, err)
				}
				return
			}
			if err != nil || o.Remote() != c.want {
				t.Fatalf("NewObject(%q) = %v, %v; want %q", c.remote, o, err, c.want)
			}
		})
	}
	// The ordinary file named .link.html keeps its own content.
	o, _ := g.NewObject(context.Background(), "dir/odd.link.html")
	rc, _ := o.Open(context.Background())
	if b, _ := io.ReadAll(rc); string(b) != "<html>mine</html>" {
		t.Errorf("ordinary .link.html file read as %q", b)
	}
}

// Open point 2: an ordinary file never loses its name to a Google file.
func TestGuardFsList_NoShadowing(t *testing.T) {
	cases := []struct {
		name  string
		setup func(d *linkDrive)
		want  []string
	}{
		{"real file with the shown name", func(d *linkDrive) {
			d.addGoogle("Mercer", "document")
			d.addFile("Mercer.gdoc.html", "mine")
		}, []string{"Mercer.gdoc.html", "Mercer.link.html"}},
		{"both names taken: the Google file is hidden", func(d *linkDrive) {
			d.addGoogle("Mercer", "document")
			d.addFile("Mercer.gdoc.html", "mine")
			d.addFile("Mercer.link.html", "also mine")
		}, []string{"Mercer.gdoc.html", "Mercer.link.html"}},
		{"real .link.html alone does not matter", func(d *linkDrive) {
			d.addGoogle("Mercer", "document")
			d.addFile("Other.link.html", "mine")
		}, []string{"Mercer.gdoc.html", "Other.link.html"}},
		{"another type is not a clash", func(d *linkDrive) {
			d.addGoogle("Mercer", "document")
			d.addFile("Mercer.gsheet.html", "mine")
		}, []string{"Mercer.gdoc.html", "Mercer.gsheet.html"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := newLinkDrive()
			c.setup(d)
			if got := shownNames(t, newLinkGuard(t, d, false), ""); !reflect.DeepEqual(got, c.want) {
				t.Errorf("listing = %v, want %v", got, c.want)
			}
		})
	}
}

func TestGuardFsList_ShadowedFilesKeepTheirContent(t *testing.T) {
	ctx := context.Background()
	d := newLinkDrive()
	gid := d.addGoogle("Mercer", "document")
	d.addFile("Mercer.gdoc.html", "mine")
	g := newLinkGuard(t, d, false)
	entries, _ := g.List(ctx, "")
	for _, e := range entries {
		o := e.(rclonefs.Object)
		rc, _ := o.Open(ctx)
		b, _ := io.ReadAll(rc)
		isGoogle := strings.Contains(string(b), "docs.google.com")
		if (o.Remote() == "Mercer.gdoc.html") == isGoogle {
			t.Errorf("%s has content %q", o.Remote(), b)
		}
		if isGoogle && o.(rclonefs.IDer).ID() != gid {
			t.Errorf("%s is not the Google file", o.Remote())
		}
	}
	// The lookup agrees with the listing.
	o, err := g.NewObject(ctx, "Mercer.gdoc.html")
	if err != nil {
		t.Fatal(err)
	}
	if rc, _ := o.Open(ctx); rc != nil {
		if b, _ := io.ReadAll(rc); string(b) != "mine" {
			t.Errorf("lookup of the shadowed name read %q, want the ordinary file", b)
		}
	}
}

// Open point 1 and the rename rules.
func TestGuardFsMove_Cases(t *testing.T) {
	cases := []struct {
		name     string
		src      string // shown name of the file to move
		dst      string
		wantErr  bool
		wantMove string // call the Drive fake must have seen, "" for none
		wantName string // name of the Google file / file afterwards
	}{
		{"rename a doc", "Mercer.gdoc.html", "Notes.gdoc.html", false, "Move Mercer.link.html -> Notes.link.html", "Notes"},
		{"move a doc to a folder", "Mercer.gdoc.html", "sub/Mercer.gdoc.html", false, "Move Mercer.link.html -> sub/Mercer.link.html", "sub/Mercer"},
		{"rename drops the suffix", "Mercer.gdoc.html", "Mercer.txt", true, "", "Mercer"},
		{"rename changes the type suffix", "Mercer.gdoc.html", "Mercer.gsheet.html", true, "", "Mercer"},
		{"rename to the generic suffix", "Mercer.gdoc.html", "Mercer.glink.html", true, "", "Mercer"},
		{"rename to the backend name", "Mercer.gdoc.html", "Mercer.link.html", true, "", "Mercer"},
		{"empty base name", "Mercer.gdoc.html", ".gdoc.html", true, "", "Mercer"},
		{"ordinary file renamed", "real.txt", "other.txt", false, "Move real.txt -> other.txt", "other.txt"},
		{"ordinary file given a Google suffix", "real.txt", "other.gdoc.html", true, "", "real.txt"},
		{"ordinary .link.html file renamed", "odd.link.html", "odd2.link.html", false, "Move odd.link.html -> odd2.link.html", "odd2.link.html"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			d := newLinkDrive()
			d.addGoogle("Mercer", "document")
			d.addFile("real.txt", "x")
			d.addFile("odd.link.html", "y")
			g := newLinkGuard(t, d, true)
			src, err := g.NewObject(ctx, c.src)
			if err != nil {
				t.Fatal(err)
			}
			got, err := g.Move(ctx, src, c.dst)
			if c.wantErr {
				if !errors.Is(err, rclonefs.ErrorPermissionDenied) {
					t.Fatalf("Move error = %v, want a permission error", err)
				}
			} else if err != nil || got.Remote() != c.dst {
				t.Fatalf("Move = %v, %v; want an object at %q", got, err, c.dst)
			}
			var moves []string
			for _, call := range d.calls {
				if strings.HasPrefix(call, "Move ") {
					moves = append(moves, call)
				}
			}
			if len(moves) == 0 && c.wantMove != "" || len(moves) > 0 && moves[0] != c.wantMove {
				t.Errorf("Drive saw %v, want %q", moves, c.wantMove)
			}
			found := false
			for _, it := range d.items {
				found = found || it.name == c.wantName
			}
			if !found {
				t.Errorf("no file named %q on Drive afterwards", c.wantName)
			}
		})
	}
}

// A renamed link file stays the same Google file, found under its new name.
func TestGuardFsMove_ResultIsTheGoogleFile(t *testing.T) {
	ctx := context.Background()
	d := newLinkDrive()
	id := d.addGoogle("Mercer", "document")
	g := newLinkGuard(t, d, true)
	src, _ := g.NewObject(ctx, "Mercer.gdoc.html")
	got, err := g.Move(ctx, src, "Notes.gdoc.html")
	if err != nil {
		t.Fatal(err)
	}
	if got.(rclonefs.IDer).ID() != id || got.Remote() != "Notes.gdoc.html" {
		t.Errorf("moved object = %s (%s)", got.Remote(), got.(rclonefs.IDer).ID())
	}
	if names := shownNames(t, g, ""); !reflect.DeepEqual(names, []string{"Notes.gdoc.html"}) {
		t.Errorf("listing after rename = %v", names)
	}
}

func TestGuardObject_LinkFileWritesRefused(t *testing.T) {
	ctx := context.Background()
	d := newLinkDrive()
	d.addGoogle("Mercer", "document")
	g := newLinkGuard(t, d, true)
	o, err := g.NewObject(ctx, "Mercer.gdoc.html")
	if err != nil {
		t.Fatal(err)
	}
	src := &fakeSrc{remote: "Mercer.gdoc.html"}
	if err := o.Update(ctx, strings.NewReader("new"), src); !errors.Is(err, errLinkReadOnly) {
		t.Errorf("Update = %v, want errLinkReadOnly", err)
	}
	if err := o.SetModTime(ctx, time.Now()); !errors.Is(err, rclonefs.ErrorCantSetModTime) {
		t.Errorf("SetModTime = %v, want ErrorCantSetModTime", err)
	}
	for _, c := range d.calls {
		if strings.HasPrefix(c, "Update") || strings.HasPrefix(c, "SetModTime") {
			t.Errorf("Drive was called: %s", c)
		}
	}
	if !errors.Is(errLinkReadOnly, rclonefs.ErrorPermissionDenied) {
		t.Error("errLinkReadOnly must map to EPERM")
	}
}

// Open point 4: no new file under a Google suffix, whichever way it is made.
func TestGuardFsPutCopy_ReservedNamesRefused(t *testing.T) {
	ctx := context.Background()
	for _, s := range googleSuffixes {
		d := newLinkDrive()
		d.addGoogle("Mercer", "document")
		d.addFile("real.txt", "x")
		g := newLinkGuard(t, d, true)
		src := &fakeSrc{remote: "new" + s}
		if _, err := g.Put(ctx, strings.NewReader("x"), src); !errors.Is(err, errLinkName) {
			t.Errorf("Put(new%s) = %v, want errLinkName", s, err)
		}
		real, _ := g.NewObject(ctx, "real.txt")
		if _, err := g.Copy(ctx, real, "copy"+s); !errors.Is(err, rclonefs.ErrorCantCopy) {
			t.Errorf("Copy to copy%s = %v, want ErrorCantCopy", s, err)
		}
		link, _ := g.NewObject(ctx, "Mercer.gdoc.html")
		if _, err := g.Copy(ctx, link, "Copy.link.html"); !errors.Is(err, rclonefs.ErrorCantCopy) {
			t.Errorf("Copy of a link file = %v, want ErrorCantCopy", err)
		}
		for _, c := range d.calls {
			if strings.HasPrefix(c, "Put") || strings.HasPrefix(c, "Copy") {
				t.Errorf("Drive was called: %s", c)
			}
		}
	}
}

// Delete sends the Google file to the Drive trash, under its shown name.
func TestGuardObject_LinkFileRemove(t *testing.T) {
	ctx := context.Background()
	d := newLinkDrive()
	d.addGoogle("Mercer", "document")
	d.addFile("Mercer.txt", "x")
	g := newLinkGuard(t, d, true)
	o, err := g.NewObject(ctx, "Mercer.gdoc.html")
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Remove(ctx); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(d.trashed, []string{"Mercer"}) {
		t.Errorf("trashed = %v, want the Google file Mercer", d.trashed)
	}
	if names := shownNames(t, g, ""); !reflect.DeepEqual(names, []string{"Mercer.txt"}) {
		t.Errorf("listing after delete = %v", names)
	}
}

// Without the link export (NAS mode) GuardFs maps nothing: an ordinary file
// is never renamed, whatever its name.
func TestGuardFsList_NoLinkObjectsNoMapping(t *testing.T) {
	d := newLinkDrive()
	d.addFile("a.gdoc.html", "x")
	d.addFile("b.link.html", "y")
	if got := shownNames(t, newLinkGuard(t, d, true), ""); !reflect.DeepEqual(got, []string{"a.gdoc.html", "b.link.html"}) {
		t.Errorf("listing = %v", got)
	}
}
