package desktop

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/feed"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/rc"
)

// Queue implements feed.QueueSource over rclone's vfs/queue call, invoked in
// process through rc.Calls (no rc server is started). The call is addressed
// to this mount's VFS by its fs name, so another VFS in the process cannot
// answer instead.
//
// vfs/queue returns {"queue": []writeback.QueueInfo} as a Go value, not JSON.
// That element type lives in vfs/vfscache/writeback, which is not on the
// import allow-list, so the fields are read by reflection (one pass, no JSON
// round trip of up to 10,000 entries). TestRcloneMount_QueueInProcess pins the
// field names against the pinned rclone version.
func (m *rcloneMount) Queue(ctx context.Context, limit int) ([]feed.QueueEntry, int, error) {
	if m.mp.VFS == nil {
		return nil, 0, errors.New("desktop: VFS not ready")
	}
	call := rc.Calls.Get("vfs/queue")
	if call == nil || call.Fn == nil {
		return nil, 0, errors.New("desktop: rclone has no vfs/queue call")
	}
	out, err := call.Fn(ctx, rc.Params{"fs": rclonefs.ConfigString(m.mp.VFS.Fs())})
	if err != nil {
		return nil, 0, fmt.Errorf("desktop: vfs/queue: %w", err)
	}
	return queueEntries(out["queue"], limit)
}

// queueEntries converts the []writeback.QueueInfo held in v (nil when the VFS
// has no cache) to at most limit entries and the total length.
func queueEntries(v any, limit int) ([]feed.QueueEntry, int, error) {
	if v == nil {
		return nil, 0, nil
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Slice {
		return nil, 0, fmt.Errorf("desktop: vfs/queue returned %T, want a slice", v)
	}
	total := rv.Len()
	out := make([]feed.QueueEntry, 0, min(total, limit))
	for i := 0; i < total && i < limit; i++ {
		el := rv.Index(i)
		if el.Kind() != reflect.Struct {
			return nil, 0, fmt.Errorf("desktop: vfs/queue entry is a %s, want a struct", el.Kind())
		}
		name, size := el.FieldByName("Name"), el.FieldByName("Size")
		tries, up := el.FieldByName("Tries"), el.FieldByName("Uploading")
		if !name.IsValid() || !size.IsValid() || !tries.IsValid() || !up.IsValid() ||
			name.Kind() != reflect.String || size.Kind() != reflect.Int64 || tries.Kind() != reflect.Int ||
			up.Kind() != reflect.Bool {
			return nil, 0, fmt.Errorf("desktop: vfs/queue entry %s has an unexpected shape", el.Type())
		}
		out = append(out, feed.QueueEntry{Name: name.String(), Size: size.Int(), Tries: int(tries.Int()), Uploading: up.Bool()})
	}
	return out, total, nil
}
