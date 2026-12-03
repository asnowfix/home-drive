// Package status serves POST /v1/status, the per-path state endpoint of the
// desktop control API (design nautilus-extension.md sections 6.6.2, 6.6.3
// and 6.7).
//
// An item combines four sources, all read from memory except the cache:
//
//   - pin and pin_root: the pin store (pins.Service.PinState);
//   - transfer and issue: the upload-queue snapshot of the change feed
//     (feed.Feed.TransferOf) and the pinner's warm-up queue
//     (pins.Service.Queued);
//   - cache: cacheprobe.Probe, one metadata read per path.
//
// The handler never calls VFS.Stat and never lists Drive.
//
// Freshness of cache: rclone writes a file's cached ranges when it closes the
// cache item, about 5 s after the last handle on the file closes. While a
// file is open or just closed, cache therefore lags the bytes on disk; the
// client learns of the change from the feed's cache record, not from this
// endpoint.
//
// Idle snapshot: the feed drops its upload snapshot when its ticker goes
// idle, and a snapshot also stays empty while nothing is queued, so an empty
// snapshot cannot tell "idle" from "nothing in flight". The handler touches
// the feed on every request. When that touch started the ticker from idle, the
// handler waits for the first step, for at most 250 ms, so a client with no
// long-poll (homedrive ctl desktop) sees the queue. It reads the snapshot
// once per batch and reports transfer from it only when one exists; with
// none (the wait expired, or the queue is empty) transfer is null, and the
// tick's item records tell a watching client to refetch.
package status
