// Package feed is the desktop change feed behind GET /v1/changes (design
// section 6.6.4 of docs/design/nautilus-extension.md): a bounded ring of
// change records with an epoch and sequence numbers, a coalescing window, a
// long-poll endpoint, and an activity ticker that watches the VFS only while
// a client is connected.
//
// The package knows nothing about rclone. The VFS is reached through the
// control.StatsSource and QueueSource interfaces, which package desktop
// implements. Producers (the pin endpoints of #219) call Emit; the status
// endpoint of #221 calls Touch and reads the upload-queue snapshot through
// Queue and TransferOf. Every method is safe on a nil *Feed.
package feed
