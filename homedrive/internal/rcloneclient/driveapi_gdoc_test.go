package rcloneclient

import (
	"context"
	"net/http"
	"testing"

	drivev3 "google.golang.org/api/drive/v3"
)

func TestPollChanges_GoogleNativeFileSkipped(t *testing.T) {
	tests := []struct {
		name     string
		mimeType string
		trashed  bool
		wantItem bool
		wantDel  bool
	}{
		{"Document", "application/vnd.google-apps.document", false, false, false},
		{"Spreadsheet", "application/vnd.google-apps.spreadsheet", false, false, false},
		{"Drawing", "application/vnd.google-apps.drawing", false, false, false},
		{"Form", "application/vnd.google-apps.form", false, false, false},
		{"TrashedDocumentStillDeletes", "application/vnd.google-apps.document", true, true, true},
		{"Folder", "application/vnd.google-apps.folder", false, true, false},
		{"Shortcut", "application/vnd.google-apps.shortcut", false, true, false},
		{"PlainFile", "text/plain", false, true, false},
		{"OfficeFile", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", false, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := newTestDriveService(t, func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(t, w, &drivev3.ChangeList{
					NewStartPageToken: "next-token",
					Changes: []*drivev3.Change{{
						FileId: "id-1",
						File: &drivev3.File{
							Id: "id-1", Name: "hd-test",
							Parents:  []string{"root-id"},
							MimeType: tt.mimeType,
							Trashed:  tt.trashed,
						},
					}},
				})
			})
			r := newTestRcloneFS(svc)
			r.rootID = "root-id"
			r.pathCache.put("root-id", "")

			changes, err := r.pollChanges(context.Background(), "start-token")
			if err != nil {
				t.Fatalf("pollChanges: %v", err)
			}
			if got := len(changes.Items) == 1; got != tt.wantItem {
				t.Fatalf("Items = %+v, want item: %v", changes.Items, tt.wantItem)
			}
			if tt.wantItem && changes.Items[0].Deleted != tt.wantDel {
				t.Errorf("Deleted = %v, want %v", changes.Items[0].Deleted, tt.wantDel)
			}
		})
	}
}

func TestPollChanges_GoogleNativeRemovalResolves(t *testing.T) {
	calls := 0
	svc := newTestDriveService(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		ch := &drivev3.Change{FileId: "id-doc", Removed: true}
		if calls == 1 {
			ch = &drivev3.Change{FileId: "id-doc", File: &drivev3.File{
				Id: "id-doc", Name: "Report", Parents: []string{"root-id"},
				MimeType: "application/vnd.google-apps.document",
			}}
		}
		writeJSON(t, w, &drivev3.ChangeList{
			NewStartPageToken: "next-token",
			Changes:           []*drivev3.Change{ch},
		})
	})
	r := newTestRcloneFS(svc)
	r.rootID = "root-id"
	r.pathCache.put("root-id", "")

	if _, err := r.pollChanges(context.Background(), "t1"); err != nil {
		t.Fatalf("first pollChanges: %v", err)
	}
	changes, err := r.pollChanges(context.Background(), "t2")
	if err != nil {
		t.Fatalf("second pollChanges: %v", err)
	}
	if len(changes.Items) != 1 || !changes.Items[0].Deleted || changes.Items[0].Path != "Report" {
		t.Fatalf("Items = %+v, want one Deleted change for Report", changes.Items)
	}
}
