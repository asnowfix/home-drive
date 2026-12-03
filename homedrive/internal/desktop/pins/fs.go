package pins

import (
	"context"
	"errors"
	"time"
)

// ErrNotExist is returned by an FS for a path that does not exist.
var ErrNotExist = errors.New("pins: path does not exist")

// Entry describes one file or directory.
type Entry struct {
	Name    string // last path element
	Size    int64
	IsDir   bool
	ModTime time.Time
}

// FS is the view of the mounted VFS the pins package needs. Paths are
// mount-relative, slash-separated, without a leading slash. Implementations
// must return promptly (with ctx.Err()) when ctx is cancelled, even if the
// remote is hanging, and map a missing path to ErrNotExist.
type FS interface {
	Stat(ctx context.Context, path string) (Entry, error)
	ReadDir(ctx context.Context, path string) ([]Entry, error)
	// ReadFile reads the first n bytes of a file, or all of it when n < 0,
	// and discards them. Reading makes the bytes resident in the VFS cache
	// and refreshes their access time.
	ReadFile(ctx context.Context, path string, n int64) error
}

// walkFiles calls fn for every file below root (root itself when it is a
// file), directory by directory. Only the listings of the directories still
// to visit are held, never the whole tree.
func walkFiles(ctx context.Context, fsys FS, root string, fn func(path string, e Entry) error) error {
	st, err := fsys.Stat(ctx, root)
	if err != nil {
		return err
	}
	if !st.IsDir {
		return fn(root, st)
	}
	stack := []string{root}
	for len(stack) > 0 {
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		ents, err := fsys.ReadDir(ctx, dir)
		if err != nil {
			return err
		}
		for _, e := range ents {
			if err := ctx.Err(); err != nil {
				return err
			}
			p := dir + "/" + e.Name
			if e.IsDir {
				stack = append(stack, p)
				continue
			}
			if err := fn(p, e); err != nil {
				return err
			}
		}
	}
	return nil
}
