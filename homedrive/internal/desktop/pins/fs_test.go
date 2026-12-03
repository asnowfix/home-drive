package pins

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"testing"
)

func TestWalkFiles_Cases(t *testing.T) {
	fsys := newFakeFS(map[string]int64{"D/a": 1, "D/s/b": 2, "D/s/t/c": 3, "E": 4})
	tests := []struct {
		name, root string
		want       []string
		wantErr    error
	}{
		{"folder", "D", []string{"D/a", "D/s/b", "D/s/t/c"}, nil},
		{"subfolder", "D/s", []string{"D/s/b", "D/s/t/c"}, nil},
		{"file root", "E", []string{"E"}, nil},
		{"missing", "nope", nil, ErrNotExist},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			err := walkFiles(context.Background(), fsys, tc.root, func(p string, _ Entry) error {
				got = append(got, p)
				return nil
			})
			sort.Strings(got)
			if !errors.Is(err, tc.wantErr) || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, %v; want %v, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestWalkFiles_StopsOnCallbackErrorAndContext(t *testing.T) {
	fsys := newFakeFS(map[string]int64{"D/a": 1, "D/b": 2})
	n := 0
	if err := walkFiles(context.Background(), fsys, "D", func(string, Entry) error { n++; return errBoom }); !errors.Is(err, errBoom) || n != 1 {
		t.Errorf("callback error: n=%d err=%v", n, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := walkFiles(ctx, fsys, "D", func(string, Entry) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled context: %v", err)
	}
}
