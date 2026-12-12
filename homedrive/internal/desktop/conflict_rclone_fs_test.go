package desktop

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	// Test-only, as in mounter_rclone_test.go: the code under test IS the
	// rclone vfs integration, so the "remote" is a local directory.
	"github.com/rclone/rclone/backend/local"
	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

// driveLikeFs is the local backend with what the conflict guard needs from
// Drive and the local backend lacks: a server-side Copy, in-place uploads
// (the local backend uploads to a .partial name then renames), MD5 as the
// only hash, a ChangeNotify so the VFS registers its callback with the relay,
// and objects whose size, mtime and MD5 are frozen when they are listed, as
// Drive's are (a local object hashes the file as it is now). Everything else
// is promoted from the local backend.
type driveLikeFs struct {
	*local.Fs
	callMu sync.Mutex
	calls  []string // "op path", one per Drive-like request (see note)
}

// note logs a call that would be one Drive request.
func (f *driveLikeFs) note(op, p string) {
	f.callMu.Lock()
	f.calls = append(f.calls, op+" "+p)
	f.callMu.Unlock()
}

// callLog returns the calls logged so far.
func (f *driveLikeFs) callLog() []string {
	f.callMu.Lock()
	defer f.callMu.Unlock()
	return append([]string(nil), f.calls...)
}

func newDriveLikeFs(t *testing.T, dir string) *driveLikeFs {
	t.Helper()
	f, err := rclonefs.NewFs(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return &driveLikeFs{Fs: f.(*local.Fs)}
}

// Features implements fs.Info.
func (f *driveLikeFs) Features() *rclonefs.Features {
	ft := *f.Fs.Features()
	ft.Copy = f.Copy
	ft.ChangeNotify = f.ChangeNotify
	ft.DirMove = nil          // not needed here and it would receive a wrapped src
	ft.PartialUploads = false // like Drive: uploads are in place, not via a .partial name
	return &ft
}

// Hashes implements fs.Info: MD5 only, as Drive.
func (f *driveLikeFs) Hashes() hash.Set { return hash.Set(hash.MD5) }

// snapObject is a listed object as Drive describes it: metadata as of the
// listing (or of the last write through it), content as of now.
type snapObject struct {
	rclonefs.Object // the local object
	fs              *driveLikeFs
	mu              sync.Mutex
	size            int64
	mtime           time.Time
	md5             string
}

func (f *driveLikeFs) snap(ctx context.Context, o rclonefs.Object) *snapObject {
	s := &snapObject{Object: o, fs: f}
	s.refresh(ctx)
	return s
}

func (s *snapObject) refresh(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.size, s.mtime = s.Object.Size(), s.Object.ModTime(ctx)
	s.md5, _ = s.Object.Hash(ctx, hash.MD5)
}

func (s *snapObject) Fs() rclonefs.Info { return s.fs }

func (s *snapObject) Size() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.size
}

func (s *snapObject) ModTime(context.Context) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mtime
}

func (s *snapObject) Hash(_ context.Context, ty hash.Type) (string, error) {
	if ty != hash.MD5 {
		return "", hash.ErrUnsupported
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.md5, nil
}

func (s *snapObject) SetModTime(ctx context.Context, t time.Time) error {
	if err := s.Object.SetModTime(ctx, t); err != nil {
		return err
	}
	s.refresh(ctx)
	return nil
}

func (s *snapObject) Update(ctx context.Context, in io.Reader, src rclonefs.ObjectInfo, opts ...rclonefs.OpenOption) error {
	if err := s.Object.Update(ctx, in, src, opts...); err != nil {
		return err
	}
	s.refresh(ctx)
	return nil
}

func (f *driveLikeFs) wrap(ctx context.Context, o rclonefs.Object, err error) (rclonefs.Object, error) {
	if err != nil {
		return nil, err
	}
	return f.snap(ctx, o), nil
}

func unsnap(o rclonefs.Object) rclonefs.Object {
	if s, ok := o.(*snapObject); ok {
		return s.Object
	}
	return o
}

// NewObject implements fs.Fs.
func (f *driveLikeFs) NewObject(ctx context.Context, remote string) (rclonefs.Object, error) {
	f.note("NewObject", remote)
	o, err := f.Fs.NewObject(ctx, remote)
	return f.wrap(ctx, o, err)
}

// List implements fs.Fs.
func (f *driveLikeFs) List(ctx context.Context, dir string) (rclonefs.DirEntries, error) {
	f.note("List", dir)
	entries, err := f.Fs.List(ctx, dir)
	for i, e := range entries {
		if o, ok := e.(rclonefs.Object); ok {
			entries[i] = f.snap(ctx, o)
		}
	}
	return entries, err
}

// Put implements fs.Fs.
func (f *driveLikeFs) Put(ctx context.Context, in io.Reader, src rclonefs.ObjectInfo, opts ...rclonefs.OpenOption) (rclonefs.Object, error) {
	o, err := f.Fs.Put(ctx, in, src, opts...)
	return f.wrap(ctx, o, err)
}

// Move implements fs.Mover.
func (f *driveLikeFs) Move(ctx context.Context, src rclonefs.Object, remote string) (rclonefs.Object, error) {
	f.note("Move", src.Remote()+" -> "+remote)
	o, err := f.Fs.Move(ctx, unsnap(src), remote)
	return f.wrap(ctx, o, err)
}

// Copy is a server-side copy (Drive's files.copy): the same bytes and mtime.
func (f *driveLikeFs) Copy(ctx context.Context, src rclonefs.Object, remote string) (rclonefs.Object, error) {
	in, err := src.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = in.Close() }()
	return f.Put(ctx, in, rclonefs.NewOverrideRemote(unsnap(src), remote))
}

// ChangeNotify never reports anything. This is the riskiest difference from
// Drive: Drive's poll re-lists changed directories by itself, which makes
// the re-list-then-touch base loss (#287) more likely there than here, where
// tests trigger the re-list with InjectChange. Tests make "remote" changes behind
// the VFS's back and nothing polls. It drains the poll channel.
func (f *driveLikeFs) ChangeNotify(ctx context.Context, _ func(string, rclonefs.EntryType), poll <-chan time.Duration) {
	go func() {
		for {
			select {
			case _, ok := <-poll:
				if !ok {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
}
