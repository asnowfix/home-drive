package desktop

import (
	"errors"
	"testing"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/rc"
)

// TestBackends_LocalRegistered fails if the non-test build of this package
// stops registering the local backend that the VFS cache needs (#234). No
// _test.go file in this package may import backend/local, or this test
// would pass on the test's own import.
func TestBackends_LocalRegistered(t *testing.T) {
	if _, err := rclonefs.Find("local"); err != nil {
		t.Fatalf("local backend not registered: %v", err)
	}
}

func TestRequireDiskCache_Cases(t *testing.T) {
	tests := []struct {
		name    string
		stats   rc.Params
		wantErr error
	}{
		{"CachePresent", rc.Params{"diskCache": rc.Params{"bytesUsed": int64(0)}}, nil},
		{"CacheMissing", rc.Params{"fs": "gdrive:"}, ErrVFSCacheDisabled},
		{"NilStats", nil, ErrVFSCacheDisabled},
		{"WrongType", rc.Params{"diskCache": "x"}, ErrVFSCacheDisabled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := requireDiskCache(tt.stats)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("requireDiskCache() = %v, want %v", err, tt.wantErr)
			}
		})
	}
}
