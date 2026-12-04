// ctl_desktop_paths.go converts the paths given on the command line into the
// mount-relative form the control API expects (design 6.6.1: relative,
// "/"-separated, no leading "/", no "." or ".."; "" is the root).
package main

import (
	"fmt"
	"path/filepath"
	"strings"
)

// toMountRelative converts one argument. It is purely lexical (the CLI never
// stats or resolves symlinks, as the agent does not either). Only absolute
// paths are accepted, and only under one of roots: mount_point and
// mount_point_resolved (the mount point with symlinks resolved).
func toMountRelative(arg string, roots ...string) (string, error) {
	if !filepath.IsAbs(arg) {
		return "", fmt.Errorf("ctl: %q is not an absolute path (give the full path under the mount, e.g. %s)",
			arg, filepath.Join(firstRoot(roots), "Docs"))
	}
	clean := filepath.Clean(arg)
	for _, root := range roots {
		if root == "" {
			continue
		}
		root = filepath.Clean(root)
		if clean == root {
			return "", nil
		}
		if rel, ok := strings.CutPrefix(clean, root+string(filepath.Separator)); ok {
			return filepath.ToSlash(rel), nil
		}
	}
	return "", fmt.Errorf("ctl: %q is not under the HomeDrive mount %s", arg, firstRoot(roots))
}

func firstRoot(roots []string) string {
	for _, r := range roots {
		if r != "" {
			return r
		}
	}
	return "<mount point>"
}

// toMountRelativeAll converts every argument, failing on the first refusal
// so nothing is sent for a partly wrong command line.
func toMountRelativeAll(args []string, roots ...string) ([]string, error) {
	out := make([]string, 0, len(args))
	for _, a := range args {
		rel, err := toMountRelative(a, roots...)
		if err != nil {
			return nil, err
		}
		out = append(out, rel)
	}
	return out, nil
}
