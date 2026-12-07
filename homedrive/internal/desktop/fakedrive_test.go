package desktop

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // Drive reports MD5, not a security use
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

// fakeDriveFs is an in-memory fs.Fs with the Drive semantics the guard cares
// about (never Google, see the homedrive-test-mocks skill):
//   - Put at an existing name updates that file in place (same ID);
//     PutUnchecked always creates a new file.
//   - Update, SetModTime, Remove and Move act by file ID; objects are
//     snapshots, refreshed by Update and SetModTime on the receiver only.
//   - Move keeps the ID; Copy and DirMove behave as server-side operations.
//     Move and Copy onto an existing name replace it (rclone's operations.Move
//     deletes the destination first); DirMove onto an existing directory fails
//     with ErrorDirExists.
//   - Directories exist after Mkdir, or implicitly as the parent of a file.
//   - Google-native documents have size -1, no MD5, and refuse Update.
//   - fail(op, err) injects an error for the next call of op; calls logs every
//     call as "op path".
//
// It also exposes PutStream and PutUnchecked as features, so a test can see
// that GuardFs hides them.
type fakeDriveFs struct {
	mu    sync.Mutex
	name  string
	files map[string]*fakeDriveFile // by ID
	dirs  map[string]bool           // explicit directories (Mkdir)
	next  int
	calls []string
	fails map[string]error
	now   time.Time

	corruptPut bool // the next PutUnchecked stores a damaged copy
}

type fakeDriveFile struct {
	id, remote, mime string
	data             []byte
	modTime          time.Time
	doc              bool
}

const fakeDocMime = "application/vnd.google-apps.document"

var errFakeGoogleDoc = errors.New("fake drive: can't update a Google document")

func newFakeDriveFs() *fakeDriveFs {
	return &fakeDriveFs{
		name: "fakedrive", files: map[string]*fakeDriveFile{}, dirs: map[string]bool{}, fails: map[string]error{},
		now: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
	}
}

func (f *fakeDriveFs) fail(op string, err error) {
	f.mu.Lock()
	f.fails[op] = err
	f.mu.Unlock()
}

func (f *fakeDriveFs) callLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// enter logs a call and consumes an injected error. Caller holds no lock.
func (f *fakeDriveFs) enter(op, path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, op+" "+path)
	if err, ok := f.fails[op]; ok {
		delete(f.fails, op)
		return err
	}
	return nil
}

// seed creates (or replaces by name) a file and returns its ID.
func (f *fakeDriveFs) seed(remote, content string, mtime time.Time) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.store(remote, []byte(content), mtime, "text/plain", false).id
}

// seedDoc creates a Google Doc at remote.
func (f *fakeDriveFs) seedDoc(remote string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.store(remote, nil, f.now, fakeDocMime, true).id
}

func (f *fakeDriveFs) byName(remote string) *fakeDriveFile {
	var best *fakeDriveFile
	for _, ff := range f.files {
		if ff.remote == remote && (best == nil || ff.id < best.id) {
			best = ff
		}
	}
	return best
}

// store updates the file named remote in place, or creates it. Lock held.
func (f *fakeDriveFs) store(remote string, data []byte, mtime time.Time, mime string, doc bool) *fakeDriveFile {
	ff := f.byName(remote)
	if ff == nil {
		f.next++
		ff = &fakeDriveFile{id: fmt.Sprintf("id%03d", f.next), remote: remote}
		f.files[ff.id] = ff
	}
	ff.data, ff.modTime, ff.mime, ff.doc = data, mtime, mime, doc
	return ff
}

// Info.
func (f *fakeDriveFs) Name() string             { return f.name }
func (f *fakeDriveFs) Root() string             { return "" }
func (f *fakeDriveFs) String() string           { return "fake drive" }
func (f *fakeDriveFs) Precision() time.Duration { return time.Millisecond }
func (f *fakeDriveFs) Hashes() hash.Set         { return hash.NewHashSet(hash.MD5) }

func (f *fakeDriveFs) Features() *rclonefs.Features {
	return (&rclonefs.Features{CanHaveEmptyDirectories: true, DuplicateFiles: true}).
		Fill(context.Background(), f)
}

func (f *fakeDriveFs) snapshot(ff *fakeDriveFile) *fakeDriveObject {
	return &fakeDriveObject{
		f: f, id: ff.id, remote: ff.remote, mime: ff.mime, doc: ff.doc,
		size: int64(len(ff.data)), modTime: ff.modTime, md5: sumMD5(ff.data, ff.doc),
	}
}

func sumMD5(data []byte, doc bool) string {
	if doc {
		return ""
	}
	s := md5.Sum(data) //nolint:gosec // see import
	return hex.EncodeToString(s[:])
}

func (f *fakeDriveFs) List(_ context.Context, dir string) (rclonefs.DirEntries, error) {
	if err := f.enter("List", dir); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out rclonefs.DirEntries
	ids := make([]string, 0, len(f.files))
	for id := range f.files {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		ff := f.files[id]
		if d, base := splitDir(ff.remote); d == dir && base != "" {
			out = append(out, f.snapshot(ff))
		}
	}
	for _, d := range f.subdirs(dir) {
		out = append(out, rclonefs.NewDir(d, f.now))
	}
	return out, nil
}

// subdirs lists the immediate subdirectories of dir. Lock held.
func (f *fakeDriveFs) subdirs(dir string) []string {
	set := map[string]bool{}
	add := func(p string) {
		if d, base := splitDir(p); d == dir && base != "" {
			set[p] = true
		}
	}
	for d := range f.dirs {
		for p := d; p != ""; p, _ = splitDir(p) {
			add(p)
		}
	}
	for _, ff := range f.files {
		d, _ := splitDir(ff.remote)
		for p := d; p != ""; p, _ = splitDir(p) {
			add(p)
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// dirExists reports whether dir has an explicit entry or holds a file. Lock held.
func (f *fakeDriveFs) dirExists(dir string) bool {
	if f.dirs[dir] {
		return true
	}
	for d := range f.dirs {
		if strings.HasPrefix(d, dir+"/") {
			return true
		}
	}
	for _, ff := range f.files {
		if strings.HasPrefix(ff.remote, dir+"/") {
			return true
		}
	}
	return false
}

// removeNamed deletes every file named remote except keep. Lock held.
func (f *fakeDriveFs) removeNamed(remote, keep string) {
	for id, ff := range f.files {
		if ff.remote == remote && id != keep {
			delete(f.files, id)
		}
	}
}

func splitDir(remote string) (dir, base string) {
	if i := strings.LastIndex(remote, "/"); i >= 0 {
		return remote[:i], remote[i+1:]
	}
	return "", remote
}

func (f *fakeDriveFs) NewObject(_ context.Context, remote string) (rclonefs.Object, error) {
	if err := f.enter("NewObject", remote); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ff := f.byName(remote)
	if ff == nil {
		return nil, rclonefs.ErrorObjectNotFound
	}
	return f.snapshot(ff), nil
}

func readAll(in io.Reader) ([]byte, error) { return io.ReadAll(in) }

func (f *fakeDriveFs) Put(_ context.Context, in io.Reader, src rclonefs.ObjectInfo, _ ...rclonefs.OpenOption) (rclonefs.Object, error) {
	if err := f.enter("Put", src.Remote()); err != nil {
		return nil, err
	}
	data, err := readAll(in)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if old := f.byName(src.Remote()); old != nil && old.doc {
		return nil, errFakeGoogleDoc
	}
	return f.snapshot(f.store(src.Remote(), data, src.ModTime(context.Background()), "text/plain", false)), nil
}

func (f *fakeDriveFs) PutUnchecked(_ context.Context, in io.Reader, src rclonefs.ObjectInfo, _ ...rclonefs.OpenOption) (rclonefs.Object, error) {
	if err := f.enter("PutUnchecked", src.Remote()); err != nil {
		return nil, err
	}
	data, err := readAll(in)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.corruptPut {
		f.corruptPut, data = false, append(data[:len(data):len(data)], '!')
	}
	f.next++
	ff := &fakeDriveFile{
		id: fmt.Sprintf("id%03d", f.next), remote: src.Remote(), data: data,
		modTime: src.ModTime(context.Background()), mime: "text/plain",
	}
	f.files[ff.id] = ff
	return f.snapshot(ff), nil
}

func (f *fakeDriveFs) PutStream(ctx context.Context, in io.Reader, src rclonefs.ObjectInfo, o ...rclonefs.OpenOption) (rclonefs.Object, error) {
	return f.Put(ctx, in, src, o...)
}

func (f *fakeDriveFs) Mkdir(_ context.Context, dir string) error {
	if err := f.enter("Mkdir", dir); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if dir != "" {
		f.dirs[dir] = true
	}
	return nil
}

func (f *fakeDriveFs) Rmdir(_ context.Context, dir string) error {
	if err := f.enter("Rmdir", dir); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.subdirs(dir)) > 0 {
		return rclonefs.ErrorDirectoryNotEmpty
	}
	for _, ff := range f.files {
		if d, _ := splitDir(ff.remote); d == dir {
			return rclonefs.ErrorDirectoryNotEmpty
		}
	}
	delete(f.dirs, dir)
	return nil
}

func (f *fakeDriveFs) Move(_ context.Context, src rclonefs.Object, remote string) (rclonefs.Object, error) {
	so, ok := src.(*fakeDriveObject)
	if !ok {
		return nil, rclonefs.ErrorCantMove // Drive type-asserts its own type
	}
	if err := f.enter("Move", so.remote+" -> "+remote); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ff, ok := f.files[so.id]
	if !ok {
		return nil, rclonefs.ErrorObjectNotFound
	}
	f.removeNamed(remote, ff.id)
	ff.remote = remote
	return f.snapshot(ff), nil
}

func (f *fakeDriveFs) Copy(_ context.Context, src rclonefs.Object, remote string) (rclonefs.Object, error) {
	so, ok := src.(*fakeDriveObject)
	if !ok {
		return nil, rclonefs.ErrorCantCopy
	}
	if err := f.enter("Copy", so.remote+" -> "+remote); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ff, ok := f.files[so.id]
	if !ok {
		return nil, rclonefs.ErrorObjectNotFound
	}
	f.next++
	cp := *ff
	cp.id, cp.remote = fmt.Sprintf("id%03d", f.next), remote
	f.removeNamed(remote, "")
	f.files[cp.id] = &cp
	return f.snapshot(&cp), nil
}

func (f *fakeDriveFs) DirMove(_ context.Context, src rclonefs.Fs, srcRemote, dstRemote string) error {
	if _, ok := src.(*fakeDriveFs); !ok {
		return rclonefs.ErrorCantDirMove // Drive type-asserts its own *Fs
	}
	if err := f.enter("DirMove", srcRemote+" -> "+dstRemote); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dirExists(dstRemote) {
		return rclonefs.ErrorDirExists
	}
	for _, ff := range f.files {
		if strings.HasPrefix(ff.remote, srcRemote+"/") {
			ff.remote = dstRemote + strings.TrimPrefix(ff.remote, srcRemote)
		}
	}
	for d := range f.dirs {
		if d == srcRemote || strings.HasPrefix(d, srcRemote+"/") {
			delete(f.dirs, d)
			f.dirs[dstRemote+strings.TrimPrefix(d, srcRemote)] = true
		}
	}
	return nil
}

func (f *fakeDriveFs) Purge(_ context.Context, dir string) error { return f.enter("Purge", dir) }

// fakeDriveObject is a snapshot of a file at one moment.
type fakeDriveObject struct {
	f                *fakeDriveFs
	id, remote, mime string
	md5              string
	size             int64
	modTime          time.Time
	doc              bool
}

func (o *fakeDriveObject) Fs() rclonefs.Info               { return o.f }
func (o *fakeDriveObject) String() string                  { return o.remote }
func (o *fakeDriveObject) Remote() string                  { return o.remote }
func (o *fakeDriveObject) Storable() bool                  { return true }
func (o *fakeDriveObject) ID() string                      { return o.id }
func (o *fakeDriveObject) MimeType(context.Context) string { return o.mime }
func (o *fakeDriveObject) ParentID() string                { return "root" }
func (o *fakeDriveObject) ModTime(context.Context) time.Time {
	o.f.mu.Lock()
	defer o.f.mu.Unlock()
	return o.modTime
}

func (o *fakeDriveObject) Size() int64 {
	o.f.mu.Lock()
	defer o.f.mu.Unlock()
	if o.doc {
		return -1
	}
	return o.size
}

func (o *fakeDriveObject) Hash(_ context.Context, ty hash.Type) (string, error) {
	if ty != hash.MD5 {
		return "", hash.ErrUnsupported
	}
	o.f.mu.Lock()
	defer o.f.mu.Unlock()
	return o.md5, nil
}

// live returns the stored file by ID. Caller holds f.mu.
func (o *fakeDriveObject) live() (*fakeDriveFile, error) {
	ff, ok := o.f.files[o.id]
	if !ok {
		return nil, rclonefs.ErrorObjectNotFound
	}
	return ff, nil
}

func (o *fakeDriveObject) SetModTime(_ context.Context, t time.Time) error {
	if err := o.f.enter("SetModTime", o.remote); err != nil {
		return err
	}
	o.f.mu.Lock()
	defer o.f.mu.Unlock()
	ff, err := o.live()
	if err != nil {
		return err
	}
	ff.modTime, o.modTime = t, t
	return nil
}

func (o *fakeDriveObject) Open(_ context.Context, _ ...rclonefs.OpenOption) (io.ReadCloser, error) {
	if err := o.f.enter("Open", o.remote); err != nil {
		return nil, err
	}
	o.f.mu.Lock()
	defer o.f.mu.Unlock()
	ff, err := o.live()
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(ff.data)), nil
}

// Update writes by file ID (not by name) and refreshes this snapshot.
func (o *fakeDriveObject) Update(_ context.Context, in io.Reader, src rclonefs.ObjectInfo, _ ...rclonefs.OpenOption) error {
	if err := o.f.enter("Update", o.remote); err != nil {
		return err
	}
	if o.doc {
		return errFakeGoogleDoc
	}
	data, err := readAll(in)
	if err != nil {
		return err
	}
	o.f.mu.Lock()
	defer o.f.mu.Unlock()
	ff, err := o.live()
	if err != nil {
		return err
	}
	ff.data, ff.modTime = data, src.ModTime(context.Background())
	o.size, o.modTime, o.md5 = int64(len(data)), ff.modTime, sumMD5(data, false)
	return nil
}

func (o *fakeDriveObject) Remove(_ context.Context) error {
	if err := o.f.enter("Remove", o.remote); err != nil {
		return err
	}
	o.f.mu.Lock()
	defer o.f.mu.Unlock()
	if _, err := o.live(); err != nil {
		return err
	}
	delete(o.f.files, o.id)
	return nil
}

// fakeSrc is the ObjectInfo of an upload (stands for the cache file object).
type fakeSrc struct {
	remote  string
	modTime time.Time
	data    string
}

func (s fakeSrc) Fs() rclonefs.Info                 { return fakeLocalInfo{} }
func (s fakeSrc) String() string                    { return s.remote }
func (s fakeSrc) Remote() string                    { return s.remote }
func (s fakeSrc) ModTime(context.Context) time.Time { return s.modTime }
func (s fakeSrc) Size() int64                       { return int64(len(s.data)) }
func (s fakeSrc) Storable() bool                    { return true }
func (s fakeSrc) Hash(_ context.Context, ty hash.Type) (string, error) {
	if ty != hash.MD5 {
		return "", hash.ErrUnsupported
	}
	return sumMD5([]byte(s.data), false), nil
}

// fakeLocalInfo stands for the local (cache) Fs of an upload source.
type fakeLocalInfo struct{}

func (fakeLocalInfo) Name() string                 { return "local" }
func (fakeLocalInfo) Root() string                 { return "/cache" }
func (fakeLocalInfo) String() string               { return "local cache" }
func (fakeLocalInfo) Precision() time.Duration     { return time.Nanosecond }
func (fakeLocalInfo) Hashes() hash.Set             { return hash.NewHashSet(hash.MD5) }
func (fakeLocalInfo) Features() *rclonefs.Features { return &rclonefs.Features{} }

func TestFakeDrive_Semantics(t *testing.T) {
	ctx := context.Background()
	t.Run("Move onto an existing name replaces it", func(t *testing.T) {
		f := newFakeDriveFs()
		f.seed("a", "new", t0)
		f.seed("b", "old", t0)
		src, _ := f.NewObject(ctx, "a")
		if _, err := f.Move(ctx, src, "b"); err != nil {
			t.Fatal(err)
		}
		o, _ := f.NewObject(ctx, "b")
		if o.(*fakeDriveObject).id != src.(*fakeDriveObject).id || o.Size() != 3 || len(f.files) != 1 {
			t.Errorf("after Move: %d files, b has id %s size %d", len(f.files), o.(*fakeDriveObject).id, o.Size())
		}
	})
	t.Run("Copy onto an existing name replaces it", func(t *testing.T) {
		f := newFakeDriveFs()
		f.seed("a", "new", t0)
		f.seed("b", "old", t0)
		src, _ := f.NewObject(ctx, "a")
		if _, err := f.Copy(ctx, src, "b"); err != nil {
			t.Fatal(err)
		}
		if o, _ := f.NewObject(ctx, "b"); o.Size() != 3 || len(f.files) != 2 {
			t.Errorf("after Copy: %d files, b size %d", len(f.files), o.Size())
		}
	})
	t.Run("DirMove onto an existing directory", func(t *testing.T) {
		f := newFakeDriveFs()
		f.seed("d/x", "x", t0)
		_ = f.Mkdir(ctx, "e")
		if err := f.DirMove(ctx, f, "d", "e"); !errors.Is(err, rclonefs.ErrorDirExists) {
			t.Errorf("DirMove = %v, want ErrorDirExists", err)
		}
	})
	t.Run("List returns directories", func(t *testing.T) {
		f := newFakeDriveFs()
		f.seed("d/x", "x", t0)
		_ = f.Mkdir(ctx, "empty")
		entries, _ := f.List(ctx, "")
		var dirs []string
		for _, e := range entries {
			if _, ok := e.(rclonefs.Directory); ok {
				dirs = append(dirs, e.Remote())
			}
		}
		if strings.Join(dirs, ",") != "d,empty" {
			t.Errorf("directories = %v", dirs)
		}
	})
}
