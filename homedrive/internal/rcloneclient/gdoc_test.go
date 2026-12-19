package rcloneclient

import (
	"errors"
	"fmt"
	"testing"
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
