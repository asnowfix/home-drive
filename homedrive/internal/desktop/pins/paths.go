package pins

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Limits of the design (Q18 and section 6.7).
const (
	// MaxRoots is the maximum number of pinned roots.
	MaxRoots = 256
	// MaxDepth is the maximum number of path elements, which bounds the
	// ancestor walk of a lookup.
	MaxDepth = 64
	// MaxBatch is the maximum number of paths in one pin or unpin request.
	MaxBatch = 100
)

// ErrInvalidPath is returned for a path that is not a clean mount-relative
// path.
var ErrInvalidPath = errors.New("pins: invalid path")

// CleanPath validates a mount-relative path and returns it without a
// trailing slash. It rejects the empty path (the mount root cannot be
// pinned), a leading slash, empty, "." and ".." elements, control
// characters, invalid UTF-8 and more than MaxDepth elements.
func CleanPath(p string) (string, error) {
	p = strings.TrimRight(p, "/")
	if p == "" || strings.HasPrefix(p, "/") || !utf8.ValidString(p) {
		return "", fmt.Errorf("%w: %q", ErrInvalidPath, p)
	}
	n := 0
	for _, el := range strings.Split(p, "/") {
		n++
		if el == "" || el == "." || el == ".." || n > MaxDepth {
			return "", fmt.Errorf("%w: %q", ErrInvalidPath, p)
		}
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%w: control character", ErrInvalidPath)
		}
	}
	return p, nil
}

// isUnder reports whether p is strictly below root.
func isUnder(p, root string) bool {
	return len(p) > len(root) && p[len(root)] == '/' && strings.HasPrefix(p, root)
}

func depth(p string) int { return strings.Count(p, "/") + 1 }

// parentOf returns the parent path, or "" for a top-level element.
func parentOf(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return ""
}
