# Desktop mode D2: bounded remote calls in `GuardFs` (design, proposed)

Issue #177, phase D2 of [`desktop-mode.md`](desktop-mode.md) section 11. Builds on the
`GuardFs` skeleton of [`desktop-conflicts.md`](desktop-conflicts.md) (D4, child C2) and
adds the scope accepted on 2026-12-03 in
[`nautilus-extension.md`](nautilus-extension.md) Q13.

There is no `docs/architecture/ARCHITECTURE.md`. The architecture references are
`homedrive/PLAN.md`, `desktop-mode.md` and the two design documents above. This document
restates what it needs from them.

Marking: **verified** means read in the code at the cited place (rclone v1.76.0, the
version `homedrive/go.mod` pins, or this repository). *Inferred* means reasoned from
code or documents but not run. **Not established** means neither, and the text says what
settles it.

## 1. The ask

Make every Drive call that a FUSE caller waits on return within a configurable few
seconds when Drive is unreachable, so the caller gets `EIO` instead of hanging for
minutes, while cached content and listed directories keep working. Also add four
observability features on the same seam: per-path transfer errors (`IssueTable`),
remote-change records in the change feed, deletion records, and Drive reachability in
`/v1/mount`.

## 2. Goals and non-goals

Goals:

- G1. A FUSE operation that needs Drive (uncached read, listing an unlisted directory,
  `mkdir`, rename, delete, `stat` of an unknown name) fails with `EIO` within
  `remote.call_timeout` (default 10 s) when Drive is unreachable. Once the agent knows
  Drive is unreachable, it fails in under 100 ms.
- G2. Cached reads, listed directories, creates and appends keep their trial timings
  (0.014-0.058 s) when Drive is unreachable.
- G3. Large downloads and uploads are never cut by a total-time deadline, only by lack of
  progress.
- G4. A dirty upload that fails while Drive is unreachable keeps being retried by the
  VFS write-back; nothing in D2 turns it into a permanent failure.
- G5. Abandoned remote calls do not accumulate: their number is capped.
- G6. The four Q13 additions: `IssueTable` (`transfer_errors`), the `ChangeNotify` tee
  plus `pins.Service.NotifyChange` (`remote_changes`), `Remove`/`Rmdir` records, and
  `drive.reachable` (`drive_reachable`).
- G7. Settle the `.Trash-<uid>` question of section 8.8 of desktop-mode.md.

Non-goals:

- **Faster upload resume after reconnection.** The trial saw queued uploads wait up to
  5 min for their own backoff timer. Kicking the write-back queue when Drive comes back
  would be nice, and section 12 Q5 proposes a cheap way, but it is not D2's acceptance.
- **An offline mode** (desktop-mode.md section 8.4 decision): no queueing of `mkdir`,
  rename or delete.
- **Bounding a download that stalls after its first byte to a few seconds.** That wait
  happens inside rclone's VFS downloader, above `GuardFs` (section 4.4). D2 bounds it to
  about `idle_timeout` + 55 s, not to `call_timeout`.
- **Changing rclone.** No upstream patch, no fork.
- **NAS mode.** Nothing here runs in or changes NAS mode.

## 3. Quality drivers

| Driver | Scenario |
|---|---|
| Responsiveness | Wi-Fi drops while GNOME Files is open. The user opens a never-listed folder: Files shows an error within 10 s, and every other uncached access in the next seconds fails in under 100 ms. Cached files still open in under 0.1 s. |
| Bounded resources (AGENTS.md "Target hardware") | Drive is unreachable for 6 h with a file manager polling the mount. Goroutines left behind by timed-out calls never exceed 16; resident memory grows by under 1 MiB; idle CPU stays near zero. |
| Data safety | A 2 GiB file written while offline is uploaded once Drive is back, whatever its upload time, and D4's conflict check still runs on it. |
| Testability | A test with a fake `fs.Fs` that never answers proves the `EIO`-class error within the configured limit, using an injected clock, without Google and without FUSE. |

## 4. Where the 150-543 s went

### 4.1 What the trial was

desktop-mode.md section 3.1: plain `rclone mount` (`cmd/mount`, bazil FUSE) with
`--contimeout 5s --timeout 20s --low-level-retries 2 --retries 1`. "Unreachable" was
made by pointing `HTTPS_PROXY` at a local CONNECT proxy and killing it, so every new
connection was **refused at once** (ECONNREFUSED; a probe confirmed it). The mount stayed
offline about 6 h.

### 4.2 Conclusion

**The flags could not bound the hang, because no time was spent where they apply.**
`ConnectTimeout` bounds the dial and the TLS handshake, `Timeout` bounds waiting for
response headers and any read or write stall on an open connection (verified:
`fs/fshttp/dialer.go` `NewDialer` lines 30-33, `fs/fshttp/http.go` `NewTransportCustom`
lines 237-238). A refused connection fails in microseconds, so neither ever fired
*(inferred from the setup)*. The time went into rclone's sleep and retry loops, which take
no context deadline:

1. **The Drive pacer serialises every call behind one escalating token** (verified).
   - ECONNREFUSED is a retriable error (`fs/fserrors/retriable_errors.go` line 13), so
     `backend/drive/drive.go` `(*Fs).shouldRetry` (line 948) returns `retry = true`.
   - `lib/pacer/pacer.go` `(*Pacer).endCall` (lines 192-204) increments the **shared**
     `ConsecutiveRetries` on every retriable failure, including the last try of a call
     (`call`, lines 220-235, ends the loop but still reports `retry`). While every call
     fails, the counter never resets.
   - `lib/pacer/pacers.go` `(*GoogleDrive).Calculate` (lines 192-209) turns that into a
     sleep of 1, 2, 4, 8, then 16 s plus up to 1 s of jitter.
   - `(*Pacer).beginCall` (lines 157-181) makes **every** call wait for the single pacer
     token, which comes back only after that sleep. The wait takes no context.
   - Result: under a sustained outage the whole Drive `Fs` runs at about one HTTP attempt
     per 16-17 s. That one slot is shared by the user's operation, the change poll every
     `--poll-interval` (`drive.go` `ChangeNotify`, lines 3247-3289) and every write-back
     retry. Each upload try is `operations.Copy` with `maxTries = LowLevelRetries`
     (`fs/operations/copy.go` line 416) around a pacer call with `LowLevelRetries` tries,
     so up to LowLevelRetries² attempts.
   - `--low-level-retries 2` only lowered the tries per call. Even `1` would not help:
     the single try still escalates the shared sleep.
2. **OAuth refresh holds a lock and retries without the request's context** (verified).
   The access token expires within an hour of losing the network. From then on, every
   request goes through `lib/oauthutil/oauthutil.go` `(*TokenSource).Token` (lines
   324-375): it holds a mutex across up to 5 refresh tries with a 1 s sleep between them,
   using the context the `Fs` was built with, not the request's. That is at least 5 s per
   request, serialised across all requests, and 5 × `ConnectTimeout` more when packets
   are dropped instead of refused.
3. **One FUSE operation is several paced calls** *(inferred)*. `mkdir`, rename, delete
   and listing an unlisted folder resolve the path through the Drive backend's directory
   cache (one paced `files.list` per unknown component) before the operation itself.
   Each call pays point 1, so one operation adds up several 16-17 s waits. The longest
   wait, rename at 543 s, is also the operation with the most calls.
4. **Not the FUSE layer, DNS or the VFS directory cache** (verified for the VFS and
   mount2, *inferred* for DNS). `vfs/dir.go` `Dir.Mkdir` (line 1108), `Dir.Remove`
   (line 1140), `Dir.Rename` (line 1259, `operations.DirMove`), `vfs/file.go` rename
   (line 262, `operations.Move`) and delete (line 682) each call the `Fs` once, with
   the VFS's own context and no retry loop. FUSE has no request timeout and does not
   retry an `EIO`. The proxy was local, so no DNS lookup could hang.

**Not established: the exact split for each measured operation.** It depends on how many
other callers held pacer slots at that moment (four dirty uploads were retrying, plus
the change poll), and the trial did not log at debug level. It does not change the
design: section 5.2 bounds the caller whichever loop the time is spent in. To have the
numbers anyway, run measurement **M1** (section 10) once C3 lands. It replays the trial
under desktop mode with `GuardFs` logging per call, then reads the rclone debug lines
`pacer: low level retry` and `Token refresh failed try`.

### 4.3 "Less than a wrapper" does not work

The issue allows "this needs less than a wrapper" if options alone reach the bound. They
do not:

- the pacer escalation (point 1) happens for any `LowLevelRetries` ≥ 1, and the drive
  options `pacer_min_sleep` and `pacer_burst` do not change the 1-16 s retry sleeps
  (`pacers.go` lines 200-209);
- the 5-try token loop and its 1 s sleeps are constants in `oauthutil.go`;
- neither waits on a context.

Options are still part of the fix (section 5.5): they shorten what an abandoned call
costs. But the wait has to be cut where the VFS calls the `Fs`, which is `GuardFs`.

### 4.4 Where a wrapper cannot reach

The uncached read path is verified as: `vfscache/downloaders/downloaders.go`
`(*Downloaders).Download` → `_ensureDownloader` → `_newDownloader` → `downloader.open`
→ `fs/chunkedreader/sequential.go` `Seek` → `openRange` → `Object.Open`. The open is
**synchronous**, and if it fails `Download` returns the error immediately (lines
249-269). So a bounded `Open` bounds the uncached read.

After a successful open, a stream that stalls is different. The downloader fails after
the connection's idle timeout. Then the waiting read is released only when
`errorCount > maxErrorCount` (10). A background kicker adds one restart attempt every
5 s (lines 27-30 and 412-445). That is about `idle_timeout` + 55 s, inside rclone, and
`GuardFs` cannot shorten it. With the breaker of section 5.3, each restart fails at once,
so it stays at about 55 s. This is the residual case named in the non-goals.

## 5. Proposed design

### 5.1 Fit

**Fit: this slots into the increment D4 already builds.** D4's child C2 creates
`GuardFs` between `vfs.New` and the Drive `fs.Fs`. Every `GuardFs` method calls the
backend through one field, `g.remote`, and D4 section 5 reserves that field for D2. D2
replaces it with a **deadline-bounded decorator** (`boundedFs`). D4's own extra calls
(`NewObject`, `List`, `Move`, `PutUnchecked`) then inherit the bounds without changing
D4's code paths. No new architectural piece is needed beyond what desktop-mode.md
section 8.1 drew ("short remote timeouts: EIO instead of minute-long hangs").

```
mount2 → vfs.VFS → GuardFs (D4: conflicts; D2: IssueTable, tee, records, trash guard)
                     │ g.remote
                     ▼
                   boundedFs (D2: deadlines, breaker, reachability)  ──▶ drive fs.Fs
```

### 5.2 `boundedFs`: one helper bounds every call

`boundedFs` implements `fs.Fs` and, through rclone's wrapper idiom
`(&fs.Features{…}).Fill(ctx, b).Mask(ctx, inner)`, exactly the optional features
`GuardFs` exposes (D4 section 6.2: `Mover`, `DirMover`, `Copier`, `Purger`,
`ChangeNotifier`, `DirCacheFlusher`, `Abouter`, `ListRer`, plus `ListPer`, which Drive
implements, `drive.go` line 2023). Objects it returns are `boundedObject`, which bounds
`Open`, `Update`, `Remove` and `SetModTime`. `Move` and `Copy` unwrap `boundedObject` before
calling Drive, for the same type-assertion reason D4 gives (`drive.go` lines 3087 and
2842).

Every method goes through one helper:

```go
// call runs fn on its own goroutine and returns its result, or a timeout
// error once d passes without completion. On timeout the inner call is
// cancelled and abandoned: it ends on its own, and its late result still
// updates reachability (5.3).
func (b *boundedFs) call(ctx context.Context, op opKind, path string,
	d time.Duration, fn func(ctx context.Context) error) error
```

- **Why a goroutine and not just `context.WithTimeout`.** rclone does honour
  cancellation in two places (verified): the HTTP request carries the context, and
  drive's `shouldRetry` stops retrying on a context error (`drive.go` line 942). The
  pacer token wait and the OAuth refresh lock (section 4.2) do not. A cancelled caller
  would still sit in `beginCall` for up to 17 s per queued call. The goroutine lets the
  caller return on time.
- **What happens to the abandoned call** *(inferred from the cited code)*. Its context is
  cancelled. It may still wait for its pacer token, or for the token lock, for up to
  about 17 s plus the queue ahead of it. Then the request fails immediately on the
  cancelled context, `shouldRetry` returns `retry = false`, and `endCall` **resets** the
  pacer's `ConsecutiveRetries` (pacer.go lines 197-203). So a cancelled call also brings
  the pacer back to no sleep, which helps recovery. A mutating call (`Mkdir`, `Move`,
  `Remove`) whose request was already sent before the deadline may still be applied on
  Drive after the caller got `EIO`. Section 7 covers this.
- **Cap.** At most `maxAbandoned = 16` abandoned calls may be alive at a time. Above
  that, `call` fails at once with `ErrDriveUnreachable` and does not start a goroutine.
  Each one costs a goroutine stack and one HTTP request state, a few tens of KiB at most
  *(inferred)*, so under 1 MiB in total. With the breaker, the cap is rarely reached.
- **Callbacks after the deadline.** `ListP` and `ListR` deliver entries through a
  callback. After a timeout, the inner call can still invoke it. `call` passes the inner
  call a guarded callback that drops entries once the caller has returned (a mutex and an
  `abandoned` flag), so the VFS never receives entries from a call that already failed.

**Deadlines by operation class:**

| Class | Methods | Bound |
|---|---|---|
| metadata | `NewObject`, `Mkdir`, `Rmdir`, `Move`, `DirMove`, `Copy` (server-side), `Purge`, `About`, `Object.Remove`, `Object.SetModTime`, `DirCacheFlush` (local, not bounded) | `call_timeout` for the whole call |
| listing | `List`, `ListP`, `ListR` | `call_timeout` to the first batch, then `call_timeout` **between** batches (the timer is reset on each callback). `List` is implemented on top of the inner `ListP` when present, so a 10,000-entry folder (about ten pages) is never cut mid-way while pages keep arriving. |
| download | `Object.Open` | `call_timeout` to the return of `Open` (time to first byte). After that, the context stays alive until the returned `ReadCloser` is closed. Stalls mid-stream are bounded by `idle_timeout` at the connection (5.5). |
| upload | `Put`, `Object.Update` (D4's `PutUnchecked` too) | **no total deadline**. Only the breaker applies before the call starts, plus `idle_timeout` on the connection. Uploads have no FUSE caller waiting on them: in cache mode `full` the VFS uploads from its write-back queue after the file is closed *(inferred from the trial: create and append took 0.014 s)*. |
| background | `ChangeNotify` | not wrapped. The Drive backend runs its own poll goroutine (`drive.go` lines 3247-3289). `boundedFs` only passes it through, and `GuardFs`'s relay sees its results (5.6). |

D4's conflict-check calls inside `Put`/`Update` (`NewObject`, `List`, `Move`) are
metadata calls on `g.remote`, so each gets `call_timeout`. A deadline between D4's move
and its upload is the half-state D4 section 6.7 already handles with its in-progress
record.

### 5.3 Breaker and reachability

A timeout alone gives `EIO` in `call_timeout` **per call**. A file manager makes many
calls, and each would wait the full timeout and leave an abandoned goroutine. A small
breaker turns "Drive is unreachable" into fast failures:

- **Classifier** (`isUnreachable(err)`, standard library only, no `fserrors` because it is
  not on the allow-list): our own `ErrRemoteTimeout`; `errors.As` a `net.Error` (dial,
  DNS, TLS handshake and response-header timeouts all are); `errors.Is` one of
  `ECONNREFUSED`, `ENETUNREACH`, `EHOSTUNREACH`, `ECONNRESET`, `ETIMEDOUT`. Any other
  error, such as a Google API error with an HTTP status, means **Drive answered**, so it
  counts as reachable. *Inferred:* an OAuth refresh failure keeps its `*url.Error` chain
  through `oauthutil`'s `%w`. If it does not, those failures count as "reachable", which
  is wrong for `drive.reachable` but harmless for the bound. C2's test table includes
  the error shapes, and M1 checks the real one.
- **States.** *Reachable*: every call goes through. *Unreachable*, entered on an
  unreachable-class result: calls fail at once with `ErrDriveUnreachable`, except one
  **probe**. The first call after `probe_interval` (5 s) since the last probe, with no
  other probe in flight, goes through with its normal bound. Any reachable-class result
  closes the breaker, whether it comes from a probe, an upload or an abandoned call
  that finishes late.
- **No synthetic traffic.** Probes are real user or write-back calls. When nobody uses
  the mount, nothing is sent. This keeps the "no connectivity probe" rule of section 8.4
  of desktop-mode.md in spirit; section 9 names it as a bend.
- **Recovery time** *(inferred)*. The pacer may still hold a 16-17 s sleep when Drive
  comes back, so the first probe can time out without having sent anything. Its
  cancellation resets the pacer (5.2), and the next probe 5 s later goes through. So
  recovery takes at most about `call_timeout` + `probe_interval` + 17 s after the network
  returns, and is usually immediate.
- **Reachability** (G6) is the breaker's state. It updates `last_ok` on any
  reachable-class result and `last_error` on any unreachable-class one.
  `boundedFs` implements `control.MountContributor`:
  - `Features()` returns `drive_reachable`;
  - `ContributeMount` fills `doc.Drive` (`control/mountdoc.go` `DriveDoc`, verified):
    `reachable` stays `null` until the first remote call completes, `last_ok` and
    `last_error` are RFC 3339 UTC times (section 12, Q3).
  On every change of state it emits `feed.Emit("", feed.KindMount)`, so the extension
  redraws "Drive unreachable" at once. Each change of state also logs one slog line at
  INFO (`op=drive_reachable`, `reachable`, `cause`). The same is not logged per call, so
  a 6 h outage does not flood the journal.
- **Staleness.** With an idle mount, `reachable` reflects the last call, which may be
  old. `last_ok` and `last_error` let a client see that. D5's quota refresh (every
  5 min, nautilus-extension.md section 6.6.2), if it calls `About` through `GuardFs`,
  keeps the value fresh at no extra cost *(inferred; D5 wiring decides)*.

### 5.4 From an `fs` error to `EIO` (verified)

`boundedFs` returns `fmt.Errorf("%w: %s %q: no answer within %s", ErrRemoteTimeout, op,
path, d)` or `ErrDriveUnreachable` wrapped the same way. Both sentinels are package
errors (`Err` prefix, `errors.Is`). The VFS passes `Fs` errors up unchanged on these
paths (`Dir.Mkdir`, `Dir.Remove`, `Dir.Rename`, `File` rename and delete, the downloader
open). `cmd/mount2/fs.go` `translateError` (lines 109-141) calls `fserrors.Cause` and maps
only the `vfs.E*` values and `fs.ErrorObjectNotFound`, `ErrorDirNotFound`, `ErrorDirExists`,
`ErrorPermissionDenied` and `ErrorNotImplemented`. Anything else becomes `syscall.EIO`.
Two rules follow:

- the sentinels must **not** wrap `context.Canceled`. `vfscache/writeback/writeback.go`
  `upload` (lines 365-377) treats `Canceled` as "retry in 5 s and reset the backoff",
  which would make every dirty item retry every 5 s for the whole outage. They must
  not wrap `fs.Error*` either, or a timeout could become `ENOENT`;
- an error that Drive actually returned (not found, permission) passes through
  unchanged and keeps its errno.

`ENOENT` from a timed-out `NewObject` is the dangerous case: the VFS could believe a
file is gone. Returning `ErrRemoteTimeout` instead of `fs.ErrorObjectNotFound` avoids it.
The C3 integration test checks it (section 10).

### 5.5 rclone options for the desktop process

`prepareRclone` (`mounter_rclone.go`) already sets rclone's process-global options for
desktop mode only. D2 adds, through `fs.GetConfig(ctx)` after `GlobalOptionsInit`:

| rclone option | rclone default | Desktop value | Why |
|---|---|---|---|
| `ConnectTimeout` (dial and TLS handshake) | 60 s | 5 s | an abandoned call caught in the OAuth refresh loop holds the token lock for 5 × this |
| `Timeout` (response headers, and a read or write stall on a connection) | 5 min | `remote.idle_timeout` (30 s) | the only bound on a stalled download or upload stream (G3) |
| `LowLevelRetries` | 10 | 3 | keeps retries on Google rate limits (`rateLimitExceeded`, 5xx) but caps an upload try at 9 attempts instead of 100 |

D1 today runs with rclone's defaults, so its hang would be longer than the trial's
*(inferred)*. These three values are worth landing first (child C1), independently of
the wrapper.

### 5.6 The Q13 additions in `GuardFs`

**`IssueTable`** (new file `issues.go`, type in `internal/desktop`):

- `Record(path, code, op string, err error)`, `Clear(path)`,
  `Lookup(path) (Issue, bool)`. `Issue` holds `{Code, Op, Since, Tries, Message}`.
- LRU of 1,000 paths (`container/list` plus a map, mutex-guarded); the oldest entry is
  dropped. `Since` is the first failure of the current streak, `Tries` counts
  consecutive failures.
- `Message` is `err.Error()` with URL query strings removed, cut at 256 bytes on a UTF-8
  boundary. It never contains file content (AGENTS.md). Drive error text can contain
  file IDs; the message is served only over the per-user socket (nautilus-extension.md
  section 6.6.1).
- Wired as D4 planned: a wrapper around D4's `Put`/`guardObject.Update` bodies records
  `upload_failed` (op `upload`) or clears; `guardObject.Open` records `download_failed`
  (op `download`) or clears. A successful `Move` or `Remove` clears the source path.
- Exposed in `POST /v1/status` through a new optional `status.IssueSource` (one method,
  `Issue(path) (status.Issue, bool)`). Merge rule in `memItem`: when the queue snapshot
  says `upload_retrying`, the code stays `upload_retrying` with the snapshot's `tries`,
  and `since` and `message` come from the table. Otherwise the table's entry is shown
  as is. Feature token `transfer_errors` is reported by the source.
- On each `Record` or `Clear`, emit `feed.Emit(path, feed.KindItem)` (the "immediate
  (`item`)" freshness of nautilus-extension.md section 6.7).

**`ChangeNotify` tee** (D4's `notifyRelay`, `guardnotify.go`). The relay function
becomes, in this order:

1. `feed.Emit(path, feed.KindItem)`;
2. `pins.NotifyChange(path)`, through a one-method interface (`pins.Service` satisfies
   it; nil before D5 wiring);
3. the stored VFS callback, unchanged.

All three are non-blocking (verified for `NotifyChange`: `pins/pinner.go` lines 137-145;
`feed.Emit` takes a mutex and appends). The feed and the pin service arrive after the
mount through setters, as D4 section 6.8 does for the feed. Before that, step 1 or 2 is
skipped. `Inject` from D4 (its own copies) goes through the same tee. Feature token
`remote_changes`.

**`Remove` records.** On success, `guardObject.Remove` emits
`feed.Emit(path, KindItem)`, `GuardFs.Rmdir` emits `feed.Emit(dir, KindItem)`, and
`GuardFs.Purge` emits `feed.Emit(dir, KindSubtree)`. Failures record nothing in the feed.
`Remove` errors go to `IssueTable` only if the maintainer wants a `delete_failed` code
(not in the extension's code list today, so not proposed).

**Feature tokens.** `GuardFs` implements `control.MountContributor` for
`transfer_errors` and `remote_changes`, each listed only when its sink (table or feed) is
wired. `boundedFs` contributes `drive_reachable`.

### 5.7 `.Trash-*` at the mount root (desktop-mode.md section 8.8)

**Evidence.** No D1 measurement of "Move to Trash" exists in the repository's documents.
desktop-mode.md lines 515-526 still say "to be measured in D1", and no other doc
mentions it. I could not read the comments on #176 or PR #182 (no shell in this run).
**The caller should check them.** If they contain a measurement, it decides this section.

*Inferred* from GLib's documented trash rules (the freedesktop.org trash spec, also
used by NAS mode, README.md lines 285-298): for a file not on the home filesystem, GLib
uses `$topdir/.Trash/$uid` only if an admin created it with the sticky bit, else
`$topdir/.Trash-$uid`, which it creates. On a FUSE mount, `$topdir` is the mount point.
So "Move to Trash" in GNOME Files would likely create `.Trash-1000` **on Drive**. It
would then move every trashed file there: still in quota, outside Drive's own trash, and
visible to every other client.

Two options:

| | Measure first (M2) | Unconditional guard (proposed) |
|---|---|---|
| What | the maintainer runs M2 (section 10) on a D1 build, then the guard is built or the item closed | `GuardFs` hides `.Trash` and `.Trash-<digits>` in root listings, answers `fs.ErrorObjectNotFound`/`ErrorDirNotFound` for them, and refuses `Mkdir`, `Put`, `Move` and `DirMove` to those root names with `fs.ErrorPermissionDenied`, which mount2 maps to `EPERM` |
| Cost | 10 min of manual testing; the guard waits on it | about 100 lines plus tests; a real Drive folder with those names at the mount root becomes invisible in the mount |
| Risk | none | dead code if GLib does not create the folder |
| Consistency | | the **same names NAS mode already excludes** (README.md line 294) |

Recommended: the unconditional guard (child C6), plus M2 to confirm what the user then
sees. The expected result is GLib failing to create the trash directory and Nautilus
offering "Delete permanently", which deletes on Drive into **Drive's** trash
(`use_trash`). This is section 12 Q2.

## 6. Alternatives considered

**A1. rclone options only** (`--contimeout`, `--timeout`, `--low-level-retries 1`). This is
the cheapest option, and the issue explicitly allows it. It loses on responsiveness: the
pacer escalation and the OAuth loop (section 4.2) ignore every option and every
context, so calls still wait 16 s or more each, and a multi-call rename still takes
minutes. Section 4.3 has the evidence. The options are kept as a complement (5.5).

**A2. Per-call `context.WithTimeout` only, no goroutine.** This is simpler and creates no
abandoned goroutines. The caller waits until rclone notices the cancellation, and
rclone notices only after the pacer token and the token lock. That brings back waits of
17 s or more per queued call, and up to 30 s behind the OAuth lock. It loses on the
responsiveness driver. Its strength, no extra goroutines, is mostly recovered by the
cap and the breaker.

**A3. A connectivity monitor** (periodic lightweight request, `EIO` for everything while
it says "down"). This gives the most predictable UX and `drive.reachable` is always
fresh. It contradicts the section 8.4 decision ("no connectivity probe") and costs
traffic and wake-ups on an idle laptop. It also still needs per-call deadlines for the
first calls after an outage starts. The breaker gets the same fast failure from real
calls only.

**A4. Bound in the FUSE layer** (a timeout around each mount2 node operation). This would
catch the downloader's 55 s residual too. But mount2 is rclone's package (`cmd/mount2`).
Wrapping it means forking the node types, and an abandoned VFS operation would keep
holding VFS locks, such as the directory mutex, so the next operation on the same
directory would hang anyway. It loses on maintainability and gives a weaker guarantee.

## 7. Consequences

Better:

- FUSE callers get `EIO` within `call_timeout`, then in under 100 ms while Drive stays
  unreachable. GNOME Files no longer freezes on an unlisted folder.
- One place (`boundedFs`) sees every remote call. That gives `drive.reachable`, per-call
  slog at DEBUG (op, duration, outcome) and the data M1 needs.
- The extension gets reasons for transfer errors, remote-change and deletion records,
  and a reachability flag.

Worse:

- **`EIO` does not prove "not applied".** A `mkdir`, rename or delete whose request
  reached Google before the deadline can still take effect. The VFS then catches up on
  the next change poll. A user who retries `mkdir` may meet `EEXIST`. Drive allows
  duplicate names, but the backend's path lookup before `Mkdir` normally finds the
  first folder *(inferred)*.
- **False `EIO` on a slow but working link.** A metadata call that legitimately takes
  more than 10 s fails, for example when Google throttles hard enough that the pacer
  sleeps 8-16 s between tries. The call is not retried by the VFS. The default leaves
  margin above the trial's 1 s, and the value is configurable.
- One goroutine per remote call (microseconds each; negligible next to an HTTPS round
  trip) and up to 16 abandoned ones during an outage.

Harder to change later:

- The class table (5.2) becomes the contract D4 and D5 rely on. A new `GuardFs` method
  must pick a class. The method-coverage test (section 10) enforces it.
- An rclone upgrade can change the pacer, the token loop or `translateError`. The
  version-pinned tests (section 10) catch the last one; the first two only change how
  long abandoned calls live, not the caller's bound.

## 8. Cross-cutting concerns

- **Security.** No new listener, no new credential handling. Error messages in
  `IssueTable` lose their URL query strings and are capped at 256 B. They are served
  only on the peer-checked Unix socket.
- **Privacy.** Paths and error text stay local (socket, journal). Nothing new goes to
  MQTT in D2.
- **Observability.** slog JSON: INFO on each reachability change, DEBUG per remote call
  (`op`, `path`, `class`, `duration_ms`, `outcome`), WARN when the abandoned-call cap is
  hit (rate-limited to one line per minute). Metrics through the control server's
  `httpx.Metrics`: `homedrive_desktop_remote_timeouts_total`,
  `homedrive_desktop_remote_abandoned` (gauge),
  `homedrive_desktop_drive_reachable` (0/1).
- **Failure modes.** A hanging Drive is bounded (5.2). Pile-up is capped (5.2). A late
  success closes the breaker (5.3). A stall after the first byte waits about
  `idle_timeout` + 55 s (4.4). Write-back keeps retrying (5.4). OAuth refresh failures
  that are not network errors (`invalid_grant`) pass through as Drive errors, which is
  `EIO` for the caller and reachable for the breaker, so they do not mask a revoked
  token as "offline".
- **Rollout and migration.** Desktop mode is pre-release, so there is no data migration.
  The cache layout is unchanged: `boundedFs` forwards `Name`, `Root`, `String`,
  `Precision` and `Hashes` like D4's `GuardFs`, so `fs.ConfigString` and fingerprints are
  identical, and D4's test pins this. The new config keys are optional with defaults. To
  turn bounding off for diagnosis, set `remote.call_timeout: 0`: the helper then calls
  through directly (breaker and reachability still run).
- **NAS mode.** Not affected. All code is in `internal/desktop`, and the rclone options
  are set in `prepareRclone`, which only `homedrive mount` runs.

## 9. Impact on existing conventions

- **desktop-mode.md section 8.4, "no connectivity probe".** Bent: the breaker sends no
  traffic of its own, but it does keep a reachability state and fails calls from it. It
  is a cache of the last result, not a probe. Called out here so the maintainer can
  reject it (Q4).
- **desktop-mode.md section 8.4** says the bound comes from `GuardFs` "or" rclone
  options. This design uses both, and shows the options alone are not enough.
- **rclone allow-list.** No new package. `boundedFs` uses `fs` (and `fs/hash`, which D4
  proposes, for `Hashes`/`Hash`). It deliberately avoids `fs/fserrors`, `fs/list` and
  `lib/pacer`: the classifier uses the standard library, and `List` is built on the
  inner `ListP` with a local callback.
- **Code conventions.** Files under 500 lines (section 11 sizes), slog JSON, `%w`,
  `Err` sentinels, table-driven `TestXxx_Case`, fakes only.
- **AGENTS.md "Target hardware".** Bounded goroutines (16), bounded table (1,000 ×
  256 B, about 400 KiB worst case as nautilus-extension.md section 6.8 budgets), no
  polling of its own.

## 10. Confirmation

Unit tests (no Google, no FUSE, injected clock):

- `TestBoundedCall_*` (table): fake inner that hangs, fails with each classifier error
  shape, succeeds late, or succeeds. Expected: a timeout error at exactly
  `call_timeout` on the fake clock, the classification, the abandoned count going up and
  down, the cap returning `ErrDriveUnreachable` without starting a goroutine, and a
  `ListP` callback after the deadline not forwarded.
- `TestBoundedFs_EveryMethodBounded`: a fake `fs.Fs` and `fs.Object` whose every method
  blocks until its context is done **and** ignores it for 1 h. Each method of `GuardFs`
  and of its objects is called through the real `GuardFs`-over-`boundedFs` stack and must
  return within the class bound. Listed exceptions: `ChangeNotify`, and the upload class,
  which must return as soon as the breaker is open. This is the test for "no method calls
  the backend directly".
- `TestBreaker_*`: open on an unreachable-class error, fast fail, one probe per
  interval, close on a late success, never open on a Google API error.
- `TestSentinel_NotCanceledNotFsError`: `errors.Is(err, context.Canceled)` is false and
  `fserrors.Cause(err)` is none of mount2's mapped values. The test lives in a
  `_test.go`, where importing `fs/fserrors` is fine: the CI grep excludes tests.
- `TestIssueTable_*` (LRU eviction, 256 B UTF-8 cut, query strip, clear on success),
  `TestNotifyRelay_TeeOrder` (feed, then pins, then VFS callback, verified with a
  recording fake: the chaining test of Q13), `TestRemoveRecords_*`, `TestTrashGuard_*`.

Integration (real `vfs.New` over the local backend wrapped as D4's C5 does, with a
hang switch on the fake):

- with the switch on, an uncached read, a `ReadDir` of an unlisted directory, `Mkdir`,
  `Rename` and `Remove` through the VFS API each return an error within
  `call_timeout` + 1 s of wall time (a short `call_timeout`, such as 300 ms, keeps the
  test fast), and the error is not `ENOENT`-class;
- a cached read and a listed directory still succeed in under 100 ms;
- a dirty file stays queued and uploads after the switch turns off.

Measurements for the maintainer (not CI):

- **M1**: replay the section 3 trial matrix (desktop-mode.md) under `homedrive mount`
  with the dead-proxy method, rclone at DEBUG and `GuardFs` at DEBUG. Record per
  operation the wall time, and the time in pacer waits and token refreshes. This settles
  the split left open in section 4.2 and checks the OAuth error chain (5.3).
- **M2**: in GNOME Files on a D1 or later build, "Move to Trash" a file in the mount;
  record whether `.Trash-<uid>` appears at the mount root on Drive (before C6) and the
  dialog shown (after C6).

Review questions: does any `GuardFs` method reach the Drive `Fs` other than through
`g.remote`? Does any sentinel wrap `context.Canceled` or an `fs.Error*`? Is every new
method of `boundedFs` in the class table?

## 11. Children (one PR each, after D4 C2 unless stated)

| # | Title | Depends on | Size | Files | Verified by |
|---|---|---|---|---|---|
| C1 | rclone options for desktop: `ConnectTimeout` 5 s, `Timeout` = `remote.idle_timeout`, `LowLevelRetries` 3; config keys `remote.call_timeout` (10 s, 0 disables, else 1-120 s) and `remote.idle_timeout` (30 s, ≥ `call_timeout`) | none (can land before D4) | ~120 | `config.go`, `mounter_rclone.go` (+ tests), `desktop.yaml` example | config table tests; a test reads `fs.GetConfig` after `prepareRclone` |
| C2 | `call` helper, abandoned cap, breaker, classifier, reachability state, clock | none (no wiring) | ~350 | `remote_call.go`, `remote_health.go` (+ tests) | `TestBoundedCall_*`, `TestBreaker_*` |
| C3 | `boundedFs` / `boundedObject` with the class table, wired as `g.remote`; sentinels and `EIO` mapping; DEBUG per-call log and metrics | C1, C2, D4 C2 | ~450 | `remote_bound.go`, `remote_boundobj.go` (+ tests), `guardfs.go` constructor, `mounter_rclone.go` | `TestBoundedFs_EveryMethodBounded`, sentinel test, integration list of section 10 |
| C4 | `drive.reachable` in `/v1/mount`, `drive_reachable`, mount record on change | C3 | ~120 | `remote_health.go`, `run.go` (+ tests) | handler test: null before the first call, then true/false with times |
| C5 | `IssueTable`, `status.IssueSource` and merge rule, `transfer_errors`, item records | C3, D4 C3 | ~300 | `issues.go`, `guardfs.go`, `guardobj.go`, `status/status.go`, `status_wiring.go` (+ tests) | `TestIssueTable_*`, status table tests |
| C6 | `ChangeNotify` tee + `pins.NotifyChange`, `Remove`/`Rmdir`/`Purge` records, `remote_changes`; `.Trash-*` root guard (or close per M2) | D4 C2, D4 C4 (feed setter) | ~250 | `guardnotify.go`, `guardobj.go`, `guardfs.go`, `trashguard.go`, `run.go` (+ tests) | `TestNotifyRelay_TeeOrder`, `TestRemoveRecords_*`, `TestTrashGuard_*` |
| C7 | docs: desktop-mode.md edits (below), PLAN.md D2 tick, M1/M2 results | C3-C6 | ~60 | docs | review |

C1 and C2 can be reviewed in parallel and before D4 lands. C4, C5 and C6 are
independent of each other. If fewer PRs are preferred, C4 folds into C3, and C7 into the
last code PR. Total about 1,650 lines including tests.

## 12. Decisions the maintainer may want to rediscuss, and open questions

| Decision | Alternatives | Why this one | How to reverse |
|---|---|---|---|
| Goroutine + abandon per call | context only (A2) | rclone's pacer and token lock ignore the context (4.2) | replace `call`'s body with a direct call; tests stay |
| Breaker with real-call probes | none (only timeouts); monitor (A3) | fast `EIO` after the first failure, bounded goroutines, no traffic | set `probe_interval` to 0 in code (always probe) |
| `call_timeout` 10 s, listing bounded per batch | 5 s; a total list deadline | margin over throttled but healthy Drive; big folders never cut | config value |
| Uploads: no total deadline | a stall watchdog in `GuardFs` | no caller waits; the connection idle timeout already bounds stalls | add a watchdog on the upload reader |
| `LowLevelRetries` 3 for desktop | 1 (fail fastest); 10 (rclone default) | keeps rate-limit resilience, caps an upload try at 9 attempts | config constant in C1 |
| Unconditional `.Trash-*` guard | measure first (M2) | same rule as NAS mode; cheap; avoids a silent trash on Drive | drop `trashguard.go` |

Open questions:

1. **Q1. `call_timeout` default**: 10 s (proposed) or 5 s (closer to "a few seconds",
   more false `EIO` under throttling)?
2. **Q2. `.Trash-*`**: was it measured in D1 (#176 comments, PR #182)? If not, accept
   the unconditional guard (C6) with M2 as confirmation, or measure first?
3. **Q3. `last_error` format**: an RFC 3339 time, mirroring `last_ok` (proposed, for
   "unreachable since"), or a short message? The schema (`*string`) allows either and
   nautilus-extension.md does not say.
4. **Q4. The breaker** bends desktop-mode.md section 8.4's "no connectivity probe"
   (section 9). Accept?
5. **Q5. Upload resume** (non-goal). When the breaker closes, `GuardFs` could call rclone's
   `vfs/queue-set-expiry` through `fs/rc` (already allowed in desktop code) to retry
   queued uploads at once, instead of after up to 5 min. *Inferred* to work from D4's
   alternative A5. Add it as a child of D2, or a later issue?
6. **Q6. `upload_failed` visibility.** The write-back never gives up, so a failing
   upload is nearly always `upload_retrying` in the snapshot. With the merge rule of 5.6,
   `upload_failed` alone shows only after the item left the queue without success.
   Is that the intended reading of nautilus-extension.md section 6.7?

## 13. Edits for desktop-mode.md (to apply in C7, not in this PR)

- **Section 8.1** (topology): under `desktop.GuardFs`, replace "short remote timeouts:
  EIO instead of minute-long hangs" with "via `boundedFs` (D2): per-call deadline,
  breaker, reachability; see desktop-guardfs.md", and add "IssueTable, change-feed tee,
  deletion records (D2)". Replace "events to MQTT + audit log + store journal" with D4's
  actual sinks (audit log, feed; MQTT in D5; no store journal, per desktop-conflicts.md
  section 6.3).
- **Section 8.4** (offline): replace "applied in `GuardFs` or via rclone's
  `--contimeout`/`--timeout`/`--low-level-retries` equivalents" with: "applied in
  `GuardFs` (desktop-guardfs.md): the trial's flags could not bound it, because the time
  goes into the Drive pacer's escalating shared sleep and the OAuth refresh loop, which
  ignore deadlines. Options are set too (`ConnectTimeout` 5 s, `Timeout` 30 s,
  `LowLevelRetries` 3)." Add: "`EIO` within `remote.call_timeout` (10 s), then
  immediately while Drive stays unreachable. A download that stalls after its first
  byte takes about 30 s + 55 s (rclone's downloader retry). `EIO` on a mutation does not
  prove it was not applied."
- **Section 8.8** (local trash): replace "Unverified and to be measured in D1 … (whose
  effect is the Drive trash)" with the outcome of Q2. If the guard is accepted: "The
  mount hides and refuses `.Trash` and `.Trash-<digits>` at its root (D2, the same names
  NAS mode excludes), so GNOME Files' 'Move to Trash' falls back to 'Delete
  permanently', whose effect is the Drive trash. Confirmed by M2 on <date>."
- **Section 11** (phases), D2 bullet: "`GuardFs` bounded remote calls (`boundedFs`:
  deadlines, breaker), `EIO` within seconds (section 8.4); `IssueTable`, `ChangeNotify`
  tee, `Remove` records and `drive.reachable` (nautilus-extension.md Q13); `.Trash-*`
  guard (8.8). The `GuardFs` skeleton itself is built by D4 (desktop-conflicts.md
  section 5). Design: desktop-guardfs.md, children C1-C7."
- **Section 12**: move the `.Trash-<uid>` handling from "settled by default" to answered,
  once Q2 is.
