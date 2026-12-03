package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/asnowfix/home-drive/homedrive/internal/tokenlock"
)

// File names inside the runtime directory.
const (
	SocketName    = "control.sock"
	DiscoveryName = "desktop.json"
	// maxSocketPath is the longest sockaddr_un path (sun_path is 108 bytes
	// including the NUL).
	maxSocketPath = 107
)

// Errors returned by Prepare.
var (
	ErrRuntimeDirOwner = errors.New("control: runtime dir is not owned by this user")
	ErrRuntimeDirMode  = errors.New("control: runtime dir must not be accessible to group or others (mode & 0077 != 0)")
	ErrSocketPathLen   = errors.New("control: socket path is longer than 107 bytes")
	ErrNotDirectory    = errors.New("control: runtime dir is not a directory")
)

// Runtime is a prepared runtime directory: it passed the ownership and mode
// checks and the discovery lock is held until Close.
type Runtime struct {
	dir  string
	lock *tokenlock.Lock
}

// Prepare validates dir and takes the exclusive lock on desktop.json.lock,
// held for the agent's lifetime. A second instance on the same runtime dir
// fails here with an error wrapping tokenlock.ErrHeld.
func Prepare(dir string) (*Runtime, error) { return prepare(dir, os.Getuid()) }

func prepare(dir string, uid int) (*Runtime, error) {
	fi, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("control: runtime dir: %w", err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%w: %q", ErrNotDirectory, dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != uid {
		return nil, fmt.Errorf("%w: %q is owned by uid %d, agent runs as %d", ErrRuntimeDirOwner, dir, st.Uid, uid)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%w: %q has mode %04o", ErrRuntimeDirMode, dir, fi.Mode().Perm())
	}
	if p := filepath.Join(dir, SocketName); len(p) > maxSocketPath {
		return nil, fmt.Errorf("%w: %d bytes: %q", ErrSocketPathLen, len(p), p)
	}
	lock, err := tokenlock.Acquire(filepath.Join(dir, DiscoveryName))
	if errors.Is(err, tokenlock.ErrHeld) {
		return nil, fmt.Errorf("control: another desktop agent is already using runtime dir %q: %w", dir, err)
	}
	if err != nil {
		return nil, fmt.Errorf("control: discovery lock: %w", err)
	}
	return &Runtime{dir: dir, lock: lock}, nil
}

// SocketPath is <runtime_dir>/control.sock.
func (r *Runtime) SocketPath() string { return filepath.Join(r.dir, SocketName) }

// DiscoveryPath is <runtime_dir>/desktop.json.
func (r *Runtime) DiscoveryPath() string { return filepath.Join(r.dir, DiscoveryName) }

// Close releases the discovery lock. Safe on nil and idempotent. The
// discovery file stays in place: the extension tells live from dead by
// whether the socket connects (design section 6.2).
func (r *Runtime) Close() {
	if r != nil {
		_ = r.lock.Release()
	}
}

// Discovery is the content of desktop.json (design section 6.2).
type Discovery struct {
	Schema             string `json:"schema"`
	API                string `json:"api"`
	Socket             string `json:"socket"`
	MountPoint         string `json:"mount_point"`
	MountPointResolved string `json:"mount_point_resolved"`
}

// writeDiscovery writes d to path, mode 0600, through a temporary file in the
// same directory and a rename, so a reader never sees a partial file.
func writeDiscovery(path string, d Discovery) error {
	body, err := json.Marshal(d)
	if err != nil {
		return fmt.Errorf("control: encode discovery: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), DiscoveryName+".tmp-*") // 0600
	if err != nil {
		return fmt.Errorf("control: create discovery temp file: %w", err)
	}
	name := tmp.Name()
	_, werr := tmp.Write(append(body, '\n'))
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("control: write discovery: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("control: publish discovery: %w", err)
	}
	return nil
}
