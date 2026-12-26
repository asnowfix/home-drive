package rcloneclient

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"google.golang.org/api/googleapi"
)

func TestClassifyQuotaErr_Cases(t *testing.T) {
	quota403 := &googleapi.Error{Code: http.StatusForbidden, Errors: []googleapi.ErrorItem{{Reason: "storageQuotaExceeded"}}}
	rate403 := &googleapi.Error{Code: http.StatusForbidden, Errors: []googleapi.ErrorItem{{Reason: "rateLimitExceeded"}}}
	quota500 := &googleapi.Error{Code: http.StatusInternalServerError, Errors: []googleapi.ErrorItem{{Reason: "storageQuotaExceeded"}}}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"storage_quota_403", quota403, true},
		{"storage_quota_403_wrapped", fmt.Errorf("copy: %w", quota403), true},
		{"rate_limit_403", rate403, false},
		{"wrong_status", quota500, false},
		{"plain_error", errors.New("storageQuotaExceeded"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyQuotaErr(tt.err)
			if is := errors.Is(got, ErrQuotaExhausted); is != tt.want {
				t.Fatalf("errors.Is(ErrQuotaExhausted) = %v, want %v (err %v)", is, tt.want, got)
			}
			if tt.err != nil && !errors.Is(got, tt.err) {
				t.Fatalf("original error lost from chain: %v", got)
			}
		})
	}
}
