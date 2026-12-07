//go:build linux

package desktop

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// staleFSType is the filesystem type of both a `homedrive mount` and a D0
// `rclone mount`; no other FUSE filesystem is ever touched.
const staleFSType = "fuse.rclone"

// recoverStale is the real RecoverStale: it reads /proc/self/mountinfo,
// re-stats and lazily unmounts through fusermount. path is canonicalised on
// its parent only, so the dead mount itself is never traversed.
func recoverStale(path string) (bool, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return false, fmt.Errorf("desktop: read mountinfo: %w", err)
	}
	defer func() { _ = f.Close() }()
	stat := func(p string) error { _, err := os.Stat(p); return err }
	return recoverStaleMount(resolveMountPoint(path), f, stat, fusermountLazy)
}

// recoverStaleMount lazily unmounts path when it is a dead fuse.rclone mount:
// the last (topmost) mountinfo entry for exactly path has type fuse.rclone
// and a fresh stat still answers ENOTCONN. It reports false, nil when any
// condition fails, and false with the error when the unmount itself fails.
func recoverStaleMount(path string, mountinfo io.Reader, stat func(string) error, unmount func(string) error) (bool, error) {
	fstype, found, err := lastMountType(mountinfo, path)
	if err != nil {
		return false, err
	}
	if !found || fstype != staleFSType {
		return false, nil
	}
	if !errors.Is(stat(path), syscall.ENOTCONN) {
		return false, nil
	}
	if err := unmount(path); err != nil {
		return false, err
	}
	return true, nil
}

// lastMountType returns the filesystem type of the last mountinfo entry whose
// mount point is path.
func lastMountType(r io.Reader, path string) (string, bool, error) {
	var fstype string
	var found bool
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		pre, post, ok := strings.Cut(sc.Text(), " - ")
		if !ok {
			continue
		}
		fields := strings.Fields(pre)
		typ := strings.Fields(post)
		if len(fields) < 5 || len(typ) < 1 || unescapeMountinfo(fields[4]) != path {
			continue
		}
		fstype, found = typ[0], true
	}
	if err := sc.Err(); err != nil {
		return "", false, fmt.Errorf("desktop: parse mountinfo: %w", err)
	}
	return fstype, found, nil
}

// unescapeMountinfo decodes the \NNN octal escapes the kernel uses for
// space, tab, newline and backslash in mountinfo paths.
func unescapeMountinfo(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// fusermountLazy runs `fusermount3 -u -z path`, falling back to `fusermount`
// (same lookup as rcloneMount.LazyUnmount).
func fusermountLazy(path string) error {
	bin, err := exec.LookPath("fusermount3")
	if err != nil {
		if bin, err = exec.LookPath("fusermount"); err != nil {
			return fmt.Errorf("desktop: lazy unmount: %w", err)
		}
	}
	out, err := exec.Command(bin, "-u", "-z", path).CombinedOutput() //nolint:gosec // fixed binary, path checked against mountinfo
	if err != nil {
		return fmt.Errorf("desktop: %s -u -z %q: %w: %s", bin, path, err, out)
	}
	return nil
}
