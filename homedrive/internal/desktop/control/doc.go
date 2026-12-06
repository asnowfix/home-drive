// Package control is the desktop-mode control server: HTTP/1.1 over a Unix
// stream socket at <runtime_dir>/control.sock, with no TCP listener (design
// nautilus-extension.md sections 6.2, 6.6.1, 6.6.2 and 6.8).
//
// It imports no rclone package: the VFS is reached through the small
// interfaces in mountdoc.go, which internal/desktop implements. NAS mode
// never creates any of it.
//
// Extension seam for later endpoints (pins, change feed, per-path status):
//
//   - Server.Handle registers a handler for a method and path.
//   - Server.AddContributor registers a MountContributor, which adds feature
//     tokens to and fills fields of the GET /v1/mount document.
//   - Server.SetSeqSource plugs in the change-feed position (seq).
//
// All three may be called before or after Start.
package control
