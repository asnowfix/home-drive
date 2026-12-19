package rcloneclient

import (
	"context"
	"log/slog"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
)

// TestRcloneFS_List_GoogleDocSharingPathWithRealFile_Cases: rclone lists a
// Google Doc as name.docx with size -1. When a real name.docx sits next to
// it, List must return the real file only, in either listing order, on
// every pass (issue #325).
func TestRcloneFS_List_GoogleDocSharingPathWithRealFile_Cases(t *testing.T) {
	real := fakeObject{remote: "cv/Resume.docx", size: 1596541, id: "id-real",
		modTime: time.Date(2026, 11, 27, 12, 41, 11, 0, time.UTC)}
	doc := fakeObject{remote: "cv/Resume.docx", size: -1, id: "id-doc",
		modTime: time.Date(2026, 11, 27, 12, 36, 42, 0, time.UTC)}
	onlyDoc := fakeObject{remote: "cv/Notes.docx", size: -1, id: "id-doc2"}

	tests := []struct {
		name    string
		entries []rclonefs.DirEntry
		wantIDs []string
	}{
		{"doc_first", []rclonefs.DirEntry{doc, real}, []string{"id-real"}},
		{"real_first", []rclonefs.DirEntry{real, doc}, []string{"id-real"}},
		{"doc_alone", []rclonefs.DirEntry{onlyDoc}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsys := &fakeListingFS{tree: map[string][]rclonefs.DirEntry{"": tt.entries}}
			r := &RcloneFS{log: slog.Default(), fsObj: fsys, pathCache: newIDPathCache()}
			for pass := 0; pass < 3; pass++ {
				objs, err := r.List(context.Background(), "")
				if err != nil {
					t.Fatalf("List: %v", err)
				}
				if len(objs) != len(tt.wantIDs) {
					t.Fatalf("pass %d: List = %+v, want ids %v", pass, objs, tt.wantIDs)
				}
				for i, o := range objs {
					if o.RemoteID != tt.wantIDs[i] {
						t.Errorf("pass %d: id = %q, want %q", pass, o.RemoteID, tt.wantIDs[i])
					}
				}
			}
		})
	}
}
