package rcloneclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
)

func TestClassifyCopyErr_Cases(t *testing.T) {
	rcloneMsg := errors.New("can't update google document type without --drive-import-formats")
	other := errors.New("googleapi: Error 403: rate limit exceeded")

	tests := []struct {
		name    string
		in      error
		wantDoc bool
		wantNil bool
	}{
		{"nil", nil, false, true},
		{"rclone gdoc refusal", rcloneMsg, true, false},
		{"wrapped by rclone", fmt.Errorf("Rcat: %w", rcloneMsg), true, false},
		{"unrelated error", other, false, false},
		{"other gdoc message is not matched", errors.New("no import format found for \"text/csv\""), false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyCopyErr(tt.in)
			if tt.wantNil {
				if got != nil {
					t.Fatalf("got %v, want nil", got)
				}
				return
			}
			if errors.Is(got, ErrGoogleDocument) != tt.wantDoc {
				t.Errorf("errors.Is(ErrGoogleDocument) = %v, want %v (err %v)",
					!tt.wantDoc, tt.wantDoc, got)
			}
			if !errors.Is(got, tt.in) {
				t.Errorf("original error lost from chain: %v", got)
			}
		})
	}
}

func TestIsGoogleNativeFile_Cases(t *testing.T) {
	tests := []struct {
		mimeType string
		want     bool
	}{
		{"application/vnd.google-apps.document", true},
		{"application/vnd.google-apps.spreadsheet", true},
		{"application/vnd.google-apps.presentation", true},
		{"application/vnd.google-apps.site", true},
		{"application/vnd.google-apps.folder", false},
		{"application/vnd.google-apps.shortcut", false},
		{"application/pdf", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.mimeType, func(t *testing.T) {
			if got := isGoogleNativeFile(tt.mimeType); got != tt.want {
				t.Errorf("isGoogleNativeFile(%q) = %v, want %v", tt.mimeType, got, tt.want)
			}
		})
	}
}

// docCalls records every mutating call made on the fake objects of one
// test, keyed by object ID.
type docCalls struct {
	removed []string
	updated []string
	size    int64
	modTime time.Time
}

// recordingObject is a fakeObject that records Remove and Update.
type recordingObject struct {
	fakeObject
	calls *docCalls
}

func (o recordingObject) Remove(context.Context) error {
	o.calls.removed = append(o.calls.removed, o.id)
	return nil
}

func (o recordingObject) Update(ctx context.Context, in io.Reader, src rclonefs.ObjectInfo, _ ...rclonefs.OpenOption) error {
	if _, err := io.Copy(io.Discard, in); err != nil {
		return err
	}
	o.calls.updated = append(o.calls.updated, o.id)
	o.calls.size, o.calls.modTime = src.Size(), src.ModTime(ctx)
	return nil
}

func (o recordingObject) String() string { return o.remote }

// docFixture builds an RcloneFS over a fake Drive folder "cv" holding
// entries. byPath is what rclone's NewObject returns for a path: the drive
// backend matches a Google Doc by its export name, so a Doc can be returned
// for "cv/X.docx" even when a real X.docx sits next to it (issue #331).
func docFixture(entries []rclonefs.DirEntry, byPath map[string]rclonefs.Object) *RcloneFS {
	fsys := &docLookupFS{
		fakeListingFS: fakeListingFS{tree: map[string][]rclonefs.DirEntry{"cv": entries}},
		objects:       byPath,
	}
	return &RcloneFS{log: slog.Default(), fsObj: fsys, pathCache: newIDPathCache()}
}

// docLookupFS is fakeListingFS with a NewObject that can return any
// rclonefs.Object, recordingObject included.
type docLookupFS struct {
	fakeListingFS
	objects map[string]rclonefs.Object
}

func (f *docLookupFS) NewObject(_ context.Context, remote string) (rclonefs.Object, error) {
	o, ok := f.objects[remote]
	if !ok {
		return nil, rclonefs.ErrorObjectNotFound
	}
	return o, nil
}

// docCase is one Google-Doc path-lookup scenario (issue #331).
type docCase struct {
	name    string
	entries []rclonefs.DirEntry
	byPath  map[string]rclonefs.Object
	wantID  string // "" means not found
}

func docCases(calls *docCalls) []docCase {
	const p = "cv/Resume.docx"
	mt := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	doc := recordingObject{fakeObject{remote: p, size: -1, id: "id-doc", modTime: mt}, calls}
	real := recordingObject{fakeObject{remote: p, size: 42, id: "id-real", modTime: mt}, calls}
	return []docCase{
		{"lone_doc", []rclonefs.DirEntry{doc}, map[string]rclonefs.Object{p: doc}, ""},
		{"doc_shadows_real_doc_first", []rclonefs.DirEntry{doc, real}, map[string]rclonefs.Object{p: doc}, "id-real"},
		{"doc_shadows_real_real_first", []rclonefs.DirEntry{real, doc}, map[string]rclonefs.Object{p: doc}, "id-real"},
		{"lookup_returns_real", []rclonefs.DirEntry{real, doc}, map[string]rclonefs.Object{p: real}, "id-real"},
		{"missing", nil, nil, ""},
	}
}

// TestRcloneFS_Stat_GoogleDocPath_Cases: Stat never resolves to a Google
// Doc. A lone Doc is ErrNotFound; a real file sharing its path wins.
func TestRcloneFS_Stat_GoogleDocPath_Cases(t *testing.T) {
	for _, tc := range docCases(&docCalls{}) {
		t.Run(tc.name, func(t *testing.T) {
			r := docFixture(tc.entries, tc.byPath)
			obj, err := r.Stat(context.Background(), "cv/Resume.docx")
			if tc.wantID == "" {
				if !errors.Is(err, ErrNotFound) {
					t.Fatalf("Stat = %+v, %v; want ErrNotFound", obj, err)
				}
				return
			}
			if err != nil || obj.RemoteID != tc.wantID {
				t.Fatalf("Stat = %+v, %v; want id %q", obj, err, tc.wantID)
			}
		})
	}
}

// TestRcloneFS_DeleteFile_GoogleDocPath_Cases: DeleteFile never trashes a
// Google Doc. A lone Doc is ErrNotFound with nothing removed; a real file
// sharing its path is the one removed.
func TestRcloneFS_DeleteFile_GoogleDocPath_Cases(t *testing.T) {
	for i, tc := range docCases(nil) {
		t.Run(tc.name, func(t *testing.T) {
			calls := &docCalls{}
			c := docCases(calls)[i]
			r := docFixture(c.entries, c.byPath)
			err := r.DeleteFile(context.Background(), "cv/Resume.docx")
			if c.wantID == "" {
				if !errors.Is(err, ErrNotFound) {
					t.Fatalf("DeleteFile = %v, want ErrNotFound", err)
				}
				if len(calls.removed) != 0 {
					t.Fatalf("removed %v, want nothing", calls.removed)
				}
				return
			}
			if err != nil {
				t.Fatalf("DeleteFile: %v", err)
			}
			if len(calls.removed) != 1 || calls.removed[0] != c.wantID {
				t.Fatalf("removed %v, want [%s]", calls.removed, c.wantID)
			}
		})
	}
}

// TestRcloneFS_MoveFile_LoneGoogleDoc: a local rename of a stale export
// must not move the Google Doc it is named after.
func TestRcloneFS_MoveFile_LoneGoogleDoc(t *testing.T) {
	calls := &docCalls{}
	c := docCases(calls)[0]
	r := docFixture(c.entries, c.byPath)
	err := r.MoveFile(context.Background(), "cv/Resume.docx", "cv/Other.docx")
	if !errors.Is(err, rclonefs.ErrorObjectNotFound) {
		t.Fatalf("MoveFile = %v, want object not found", err)
	}
}

// TestRcloneFS_UpdateShadowedFile_Cases: when rclone refuses an upload
// because Put resolved the path to a Google Doc, a real file sharing the
// path is updated in place; with no real file the refusal stands and the
// Doc is never updated.
func TestRcloneFS_UpdateShadowedFile_Cases(t *testing.T) {
	src := filepath.Join(t.TempDir(), "Resume.docx")
	if err := os.WriteFile(src, []byte("new bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	mt := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	if err := os.Chtimes(src, mt, mt); err != nil {
		t.Fatal(err)
	}
	rcatErr := fmt.Errorf("copy: %w", ErrGoogleDocument)
	for i, tc := range docCases(nil)[:3] { // the cases where Put meets the Doc
		t.Run(tc.name, func(t *testing.T) {
			calls := &docCalls{}
			c := docCases(calls)[i]
			r := docFixture(c.entries, c.byPath)
			obj, err := r.updateShadowedFile(context.Background(), src, "cv/Resume.docx", rcatErr)
			if c.wantID == "" {
				if !errors.Is(err, ErrGoogleDocument) || len(calls.updated) != 0 {
					t.Fatalf("err = %v, updated %v; want ErrGoogleDocument, nothing updated", err, calls.updated)
				}
				return
			}
			if err != nil || obj.RemoteID != c.wantID {
				t.Fatalf("updateShadowedFile = %+v, %v; want id %q", obj, err, c.wantID)
			}
			if len(calls.updated) != 1 || calls.updated[0] != c.wantID {
				t.Fatalf("updated %v, want [%s]", calls.updated, c.wantID)
			}
			if calls.size != int64(len("new bytes")) || !calls.modTime.Equal(mt) {
				t.Errorf("update info size=%d mtime=%v, want %d %v", calls.size, calls.modTime, len("new bytes"), mt)
			}
		})
	}
}
