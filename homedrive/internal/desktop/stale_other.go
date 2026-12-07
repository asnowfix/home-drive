//go:build !linux

package desktop

// recoverStale is a no-op off Linux: there is no /proc/self/mountinfo, and
// the stale-mount case is a FUSE-on-Linux one.
func recoverStale(string) (bool, error) { return false, nil }
