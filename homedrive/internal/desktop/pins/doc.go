// Package pins is the desktop-mode pin store, pin rules and pinner (design
// nautilus-extension.md sections 6.4, 6.6.2 and 6.7, desktop-mode.md section
// 8.2, option O1).
//
//   - The store keeps at most MaxRoots pinned roots (mount-relative paths) in
//     memory and persists them atomically as one small JSON file below the
//     agent's state_dir.
//   - Service.Pin and Service.Unpin implement the pin rules: absorption of
//     inner pins, no-op pins below a pinned folder, the 80% rule and the
//     sizing deadline.
//   - The pinner keeps pinned folders warm in the VFS cache (a bounded queue
//     of files to read fully, one-byte touches afterwards) so LRU eviction
//     takes unpinned items first.
//   - RegisterHandlers mounts POST /v1/pin and /v1/unpin on the control
//     server and adds the pin fields and feature tokens to GET /v1/mount.
//
// Hooks for the other children of epic #217: Service.SetOnChange (change
// feed, #220) and Service.PinState / Service.Queued (per-path status, #221).
//
// The package imports no rclone package: the VFS is reached through the FS
// interface, which internal/desktop implements.
package pins
