# Desktop mode D2: bounded remote calls in `GuardFs` (design, revision 2)

Issue #177, phase D2 of [`desktop-mode.md`](desktop-mode.md) section 11. Builds on the
`GuardFs` skeleton of [`desktop-conflicts.md`](desktop-conflicts.md) (D4, as merged:
child C2, #245) and adds the scope accepted on 2026-12-03 in
[`nautilus-extension.md`](nautilus-extension.md) Q13.

Revision 2 (2026-12-06) applies the design review: a narrower error classifier, the probe
slot no longer held by uploads, alignment with the merged D4 design (copy then update by
ID, identical-copy reuse, no change-feed setter in D4, `PutUnchecked` on `g.remote`),
cleanup of late `Open` results, the rename-destination hazard, a throttling rule for the
breaker, and the reviewer's principal decisions (section 12).

**Status (2026-12-09, issue #263).** D2 is built: children C1 to C8 are merged into
`campaign/252-desktop-guardfs` (#267, #265, #279, #283, #284, #295, #270, #269). The
reasoning below is the design's. Where the merged code differs from it, or says more, a
paragraph starting **As built** gives the code's behaviour, checked against
`remote_*.go`, `guardfs.go`, `guardreach.go`, `issues.go`, `trashguard.go` and
`mounter_rclone.go` at 11f398c. Measurement M1 (real Drive) has not been run; section 10
lists what was measured instead.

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
`/v1/mount`. Settle the `.Trash-<uid>` question of desktop-mode.md section 8.8.

## 2. Goals and non-goals

Goals:

- G1. A FUSE operation that needs Drive (uncached read, listing an unlisted directory,
  `mkdir`, rename, delete, `stat` of an unknown name) fails with `EIO` within
  `remote.call_timeout` (default **5 s**) when Drive is unreachable. Once the agent knows
  Drive is unreachable, it fails in under 100 ms.
- G2. Cached reads, listed directories, creates and appends keep their trial timings
  (0.014-0.058 s) when Drive is unreachable.
- G3. Large downloads and uploads are never cut by a total-time deadline, only by lack of
  progress.
- G4. A dirty upload that fails while Drive is unreachable keeps being retried by the
  VFS write-back, and is uploaded once Drive is back even if nobody touches the mount.
- G5. Abandoned remote calls do not accumulate: their number is capped.
- G6. The four Q13 additions: `IssueTable` (`transfer_errors`), the `ChangeNotify` tee
  plus `pins.Service.NotifyChange` (`remote_changes`), `Remove`/`Rmdir` records, and
  `drive.reachable` (`drive_reachable`).
- G7. The `.Trash-<uid>` question, as #177 states it: measure, then guard only if needed.

Non-goals:

- **Faster upload resume after reconnection.** The trial saw queued uploads wait up to
  5 min for their own backoff timer. Section 13 Q3 proposes a cheap way; it is not D2's
  acceptance.
- **Prometheus metrics** for timeouts and reachability (principal decision; #177 does not
  ask for them). slog lines and `/v1/mount` carry the information.
- **An offline mode** (desktop-mode.md section 8.4 decision): no queueing of `mkdir`,
  rename or delete.
- **Bounding a download that stalls after its first byte to a few seconds.** That wait
  happens inside rclone's VFS downloader, above `GuardFs` (section 4.4).
- **Changing rclone.** No upstream patch, no fork.
- **NAS mode.** Nothing here runs in or changes NAS mode.

## 3. Quality drivers

| Driver | Scenario |
|---|---|
| Responsiveness | Wi-Fi drops while GNOME Files is open. The user opens a never-listed folder: Files shows an error within 5 s, and every other uncached access in the next seconds fails in under 100 ms. Cached files still open in under 0.1 s. |
| Bounded resources (AGENTS.md "Target hardware") | Drive is unreachable for 6 h with a file manager polling the mount. Goroutines left behind by timed-out calls never exceed 16; resident memory grows by under 1 MiB; idle CPU stays near zero. |
| Data safety | A 2 GiB file written while offline is uploaded once Drive is back, whatever its upload time; D4's conflict check still runs on it; a rename during an outage never creates a duplicate name on Drive. |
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
`ConnectTimeout` bounds the dial and the TLS handshake. `Timeout` bounds waiting for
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
   wait, rename at 543 s, is also the operation with the most calls (`vfs/file.go`
   line 261 does a `NewObject` before the move).
4. **Not the FUSE layer, DNS or the VFS directory cache** (verified for the VFS and
   mount2, *inferred* for DNS). `vfs/dir.go` `Dir.Mkdir` (line 1108), `Dir.Remove`
   (line 1140), `Dir.Rename` (line 1259, `operations.DirMove`), `vfs/file.go` rename
   (lines 261-262) and delete (line 682) call the `Fs` with the VFS's own context and no
   retry loop. FUSE has no request timeout and does not retry an `EIO`. The proxy was
   local, so no DNS lookup could hang.

**Not established: the exact split for each measured operation.** It depends on how many
other callers held pacer slots at that moment (four dirty uploads were retrying, plus
the change poll), and the trial did not log at debug level. It does not change the
design: section 5.2 bounds the caller whichever loop the time is spent in. Measurement
**M1** (section 10) gives the numbers.

### 4.3 "Less than a wrapper" does not work

The issue allows "this needs less than a wrapper" if options alone reach the bound. They
do not:

- the pacer escalation (point 1) happens for any `LowLevelRetries` ≥ 1, and the drive
  options `pacer_min_sleep` and `pacer_burst` do not change the 1-16 s retry sleeps
  (`pacers.go` lines 200-209);
- the 5-try token loop and its 1 s sleeps are constants in `oauthutil.go`;
- neither waits on a context.

Options are still part of the fix (section 5.6): they shorten what an abandoned call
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
so it stays at about 55 s.

## 5. Proposed design

### 5.1 Fit

**Fit: this slots into the increment D4 builds.** D4's child C2 (#245) creates `GuardFs`
between `vfs.New` and the Drive `fs.Fs`. Every `GuardFs` method calls the backend through
one field, `g.remote`, and D4 section 5 reserves that field for D2. D2 replaces it with a
**deadline-bounded decorator** (`boundedFs`). D4's own extra calls then inherit the
bounds without changing D4's code paths: `NewObject`, `List`, server-side `Copy`,
`Update` and `SetModTime` by ID, `PutUnchecked`. No new architectural piece is needed
beyond what desktop-mode.md section 8.1 drew ("short remote timeouts: EIO instead of
minute-long hangs").

```
mount2 → vfs.VFS → GuardFs (D4: conflicts; D2: IssueTable, tee, records, rename guard)
                     │ g.remote
                     ▼
                   boundedFs (D2: deadlines, breaker, reachability)  ──▶ drive fs.Fs
```

### 5.2 `boundedFs`: one helper bounds every call

**Interface.** `boundedFs` implements `fs.Fs` and, through rclone's wrapper idiom
`(&fs.Features{…}).Fill(ctx, b).Mask(ctx, inner)`, these features:

- the ones `GuardFs` exposes (D4 section 6.2): `Mover`, `DirMover`, `Copier`, `Purger`,
  `ChangeNotifier`, `DirCacheFlusher`, `Abouter`, `ListRer`, `Shutdowner` and
  `CleanUpper`;
- `ListPer`, which Drive implements (`drive.go` line 2023);
- **`PutUncheckeder`**, because D4 section 6.5.2 calls `PutUnchecked` on `g.remote` to
  upload a remote-newer copy. `GuardFs` itself still must not expose it (D4's bypass
  rule), and `boundedFs` is never handed to the VFS, so this opens no bypass.

Objects it returns are `boundedObject`, which bounds `Open`, `Update`, `Remove` and
`SetModTime`, and forwards `ID()` and `MimeType()`. `Move` and `Copy` unwrap
`boundedObject` before calling Drive, for the type-assertion reason D4 gives
(`drive.go` lines 3087 and 2842). `Shutdown` and `DirCacheFlush` are local and pass
through unbounded; `CleanUp` is a metadata call.

Every method goes through one helper:

```go
// call runs fn on its own goroutine and returns its result, or a timeout
// error once d passes without completion. If the caller's ctx ends first,
// call returns ctx.Err() itself, unwrapped. On timeout the inner call is
// cancelled and abandoned: it ends on its own, its late result still updates
// reachability (5.3), and a late resource (an Open's ReadCloser) is closed.
func (b *boundedFs) call(ctx context.Context, op opKind, path string,
	d time.Duration, fn func(ctx context.Context) error) error
```

**Why a goroutine and not just `context.WithTimeout`.** rclone does honour cancellation
in two places (verified): the HTTP request carries the context, and drive's
`shouldRetry` stops retrying on a context error (`drive.go` line 942). The pacer token
wait and the OAuth refresh lock (section 4.2) do not. A cancelled caller would still sit
in `beginCall` for up to 17 s per queued call. The goroutine lets the caller return on
time.

**The caller's own cancellation.** If the caller's `ctx` is done before the deadline,
`call` returns `ctx.Err()` unwrapped (`context.Canceled` or `DeadlineExceeded`) and the
breaker ignores it. This matters for uploads: `vfscache/writeback/writeback.go`
`_cancelUpload` (line 393) cancels an upload when the file is written again, and
`upload` (lines 365-377) treats `context.Canceled` as "retry in 5 s, reset the backoff".
That must keep working, and it must not count as Drive being unreachable.

**What happens to the abandoned call** *(inferred from the cited code)*:

- Its context is cancelled. It may still wait for its pacer token, or for the token
  lock, for up to about 17 s plus the queue ahead of it (or about 30 s behind the token
  lock, section 5.3).
- Then the request fails immediately on the cancelled context, `shouldRetry` returns
  `retry = false`, and `endCall` **resets** the pacer's `ConsecutiveRetries` (pacer.go
  lines 197-203). So a cancelled call also brings the pacer back to no sleep, which
  helps recovery. A version-pinned test pins the pacer half of this (section 10).
- If it completes successfully after all, its result is discarded. Resources are
  released: a late `Open` closes its `ReadCloser`, and a late `ListP` or `ListR` has its
  entries dropped. The callback passed to the inner call checks an `abandoned` flag under
  a mutex, so the VFS never receives entries from a call that already failed.
- A mutating call (`Mkdir`, `Move`, `Remove`) whose request was already sent before the
  deadline may still be applied on Drive after the caller got `EIO` (section 7).

**Cap.** At most `maxAbandoned = 16` abandoned calls may be alive at a time. Above that,
`call` fails at once with `ErrDriveUnreachable` and does not start a goroutine. Each one
costs a goroutine stack and one HTTP request state, a few tens of KiB at most
*(inferred)*, so under 1 MiB in total. With the breaker, the cap is rarely reached.

**Deadlines by operation class:**

| Class | Methods | Bound |
|---|---|---|
| metadata | `NewObject`, `Mkdir`, `Rmdir`, `Move`, `DirMove`, `Copy` (server-side), `Purge`, `About`, `CleanUp`, `Object.Remove`, `Object.SetModTime` | `call_timeout` for the whole call |
| listing | `List`, `ListP`, `ListR` | `call_timeout` to the first batch, then `call_timeout` **between** batches (the timer is reset on each callback). `List` is implemented on top of the inner `ListP`, so a 10,000-entry folder (about ten pages) is never cut while pages keep arriving. |
| download | `Object.Open` | `call_timeout` until `Open` returns (time to first byte). After that, the context stays alive until the returned `ReadCloser` is closed. Stalls mid-stream are bounded by `idle_timeout` at the connection (5.6). |
| upload | `Put`, `PutUnchecked`, `Object.Update` | **no total deadline**. The breaker applies before the call starts (5.3), plus `idle_timeout` on the connection. Uploads have no FUSE caller waiting: in cache mode `full` the VFS uploads from its write-back queue after the file is closed *(inferred from the trial: create and append took 0.014 s)*. |
| background | `ChangeNotify` | not wrapped. The Drive backend runs its own poll goroutine (`drive.go` lines 3247-3289). `boundedFs` passes it through, and `GuardFs`'s relay sees its results (5.7). |
| local | `Shutdown`, `DirCacheFlush`, `Name`, `Root`, `String`, `Precision`, `Hashes`, `Features` | not bounded, forwarded |

**Interaction with D4 (as merged):**

- D4's conflict-check calls inside `Put`/`Update` (`NewObject(P)`, the `List(parent)` used
  for naming) are metadata or listing calls, so each gets `call_timeout`.
- Local newer is a server-side `Copy` to `.old.<N>`, then `Update` of `P` by ID (D4
  6.5.1). A timeout after the copy leaves the item dirty. The write-back retries, and the
  retry finds the copy by size and MD5 and reuses it (D4 6.6, identical-copy reuse). No
  in-progress record is involved.
- **Large files.** A server-side `Copy` of a large file can take longer than 5 s
  *(inferred: Drive copies synchronously)*. It then times out from `GuardFs`'s point of
  view while Drive finishes it. The retry converges through copy reuse. If the retry
  lists the folder before the late copy appears, it can make one more copy; each
  write-back backoff step makes that less likely. Accepted; section 12 lists a longer
  bound for `Copy` as the alternative.

### 5.3 Breaker and reachability

A timeout alone gives `EIO` in `call_timeout` **per call**. A file manager makes many
calls, and each would wait the full timeout and leave an abandoned goroutine. A small
breaker turns "Drive is unreachable" into fast failures.

**Classifier** (`classify(ctx, err)`, standard library only: `fs/fserrors` is not on the
allow-list). Rules apply in order, and the first match wins:

| # | Condition | Class |
|---|---|---|
| 1 | `err == nil` | reachable |
| 2 | the caller's `ctx.Err() != nil`, or `errors.Is(err, context.Canceled)` | neutral (no state change) |
| 3 | `errors.Is(err, ErrRemoteTimeout)` (our own deadline) | unreachable, unless rule M3 below |
| 4 | `errors.As` a `*net.OpError` or a `*net.DNSError` | unreachable |
| 5 | `errors.As` a `net.Error` **with `Timeout() == true`** (dial, TLS handshake and response-header timeouts) | unreachable |
| 6 | `errors.Is` one of `ECONNREFUSED`, `ENETUNREACH`, `EHOSTUNREACH`, `ECONNRESET`, `ETIMEDOUT`; or `io.EOF` / `io.ErrUnexpectedEOF` inside a `*url.Error` (a connection dropped mid-request) | unreachable |
| 7 | anything else, including Google API errors with an HTTP status | reachable (Drive or a local layer answered) |

Two shapes would be misread by a plain `errors.As(err, &net.Error)`, so the test table
includes both:

- `net/http` wraps every transport error in `*url.Error`, which itself implements
  `net.Error`. `*url.Error{Err: context.Canceled}` is what the write-back's
  `_cancelUpload` produces; it is neutral by rule 2.
- `invalid_grant` comes back from `oauthutil.maybeWrapOAuthError`, which rebuilds the
  error with `%s` (line 313, verified), so the chain is lost. It arrives as a `*url.Error`
  around a plain error, has no `Timeout()`, and falls to rule 7. A revoked token
  therefore reads as reachable and gives `EIO`; it is not reported as "offline".

As built, the http2 "client connection lost" error, which is a plain string error, is not
recognised and reads as reachable (a known gap in `classify`'s doc comment; M1 would show
whether it occurs).

*Inferred:* a network failure during an OAuth refresh keeps its chain
(`"couldn't fetch token: %w"`, line 377), so rule 4 matches it. M1 checks this.

**Rule M3, throttling is not an outage.** A timeout (rule 3) does not open the breaker if
a reachable-class result was seen within the last `call_timeout`. A throttled Drive
(`rateLimitExceeded`, pacer sleeping 8-16 s) keeps answering some calls, so it keeps the
breaker closed; individual calls may still time out.

**States:**

- **Reachable**: every call goes through.
- **Unreachable**, entered on an unreachable-class result: calls fail at once with
  `ErrDriveUnreachable`, except one **probe**. The first metadata, listing or download
  call after `probe_interval` (5 s) since the last probe, with no probe in flight,
  goes through with its normal bound. Any reachable-class result closes the breaker,
  whether it comes from a probe, an upload or an abandoned call that finishes late.
- **The probe slot is never held longer than `call_timeout`**, whatever happens to the
  call. A probe that times out is abandoned like any other call and releases the slot.
- **Uploads never take the probe slot.** An unbounded upload could hold it for minutes
  and keep the mount in `EIO` after Drive returns. When the breaker is open, an upload
  first runs a bounded `NewObject` of its own path as the probe, if the slot is free and
  the interval has passed. It proceeds only if that probe closes the breaker; otherwise
  it fails with `ErrDriveUnreachable` and the write-back retries later. So a mount with
  dirty files and no user activity still recovers at the next write-back retry (G4).
  D4 already starts each guarded upload with `NewObject(P)`, but `boundedFs` does not
  rely on that.

**No synthetic traffic.** Probes are real user or write-back calls, or the single
`NewObject` an upload needs anyway. When nobody uses the mount and nothing is dirty,
nothing is sent. Section 9 names this as a bend of the "no connectivity probe" rule.

**Recovery time.**

- Refused connections (the trial), *inferred*: the pacer may still hold a 16-17 s sleep
  when Drive comes back, so the first probe can time out without having sent anything.
  Its cancellation resets the pacer (5.2), and the next probe 5 s later goes through.
  That is at most about `call_timeout` + `probe_interval` + 17 s, and usually immediate.
- **Dropped packets with an expired token: not established.** Each abandoned call can
  hold the token lock for up to 5 × (`ConnectTimeout` + 1 s) = 30 s, the calls queue
  behind it, and while the abandoned cap is full, probes are refused. Recovery should
  follow the first successful refresh try, but the bound is not shown. M1 measures it
  with a blackholing proxy and a token whose expiry is set in the past.

**Reachability** (G6) is the breaker's state:

- It updates `last_ok` on any reachable-class result and `last_error` on any
  unreachable-class one.
- `GuardFs` (not `boundedFs`) is the `control.MountContributor` (`guardreach.go`,
  `guardnotify.go`; `GuardFs.Contributor()`). `Features()` returns `drive_reachable` when
  the remote calls are bounded. `ContributeMount` fills `doc.Drive` (`control/mountdoc.go`
  `DriveDoc`): `reachable` stays `null` until the first remote call completes, and
  `last_ok` and `last_error` are RFC 3339 UTC times, `null` until they happen (section
  13, Q1). Without `withBounds` the block stays all `null`.
- On every change of state, and on the first result (unknown to known), it emits
  `feed.Emit("", feed.KindMount)` (verified:
  `feed.Emit` is nil-safe and non-blocking, `feed/feed.go` lines 94-117), and logs one
  slog line at INFO (`op=drive_reachable`, `reachable`, `cause`). It does not log per
  failed call, so a 6 h outage does not flood the journal.
- **As built: fixed values.** The probe interval is the constant
  `DefaultProbeInterval` (5 s); `desktop.yaml` has no key for it. The abandoned-call cap
  (16) also counts against a closed breaker: at the cap a call fails with
  `ErrDriveUnreachable` without starting a goroutine. With `remote.call_timeout: 0` no
  call has a deadline, but the breaker still runs: it opens only on a network-class error
  (rules 4 to 6; there is no `ErrRemoteTimeout`), and the probe slot is held for one probe interval
  instead of `call_timeout`.
- **Staleness.** With an idle mount, `reachable` reflects the last call, which may be
  old; `last_ok` and `last_error` let a client see that. If D5's quota refresh calls
  `About` through `GuardFs`, it keeps the value fresh at no extra cost *(inferred)*.

### 5.4 From an `fs` error to `EIO` (verified)

`boundedFs` returns `fmt.Errorf("%w: %s %q: no answer within %s", ErrRemoteTimeout, op,
path, d)`, or `ErrDriveUnreachable` wrapped the same way. Both sentinels are package
errors (`Err` prefix, `errors.Is`). The VFS passes `Fs` errors up unchanged on these
paths: `Dir.Mkdir`, `Dir.Remove`, `Dir.Rename`, `File` rename and delete, and the
downloader open. `cmd/mount2/fs.go` `translateError` (lines 109-141) calls
`fserrors.Cause` and maps only the `vfs.E*` values and `fs.ErrorObjectNotFound`,
`ErrorDirNotFound`, `ErrorDirExists`, `ErrorPermissionDenied` and `ErrorNotImplemented`.
Anything else becomes `syscall.EIO`. Two rules follow:

- the sentinels must not wrap `context.Canceled` (the write-back would retry every 5 s
  for the whole outage, 5.2) and must not wrap any `fs.Error*`, or a timeout could become
  `ENOENT`;
- an error that Drive actually returned (not found, permission) passes through
  unchanged and keeps its errno.

### 5.5 The rename-destination hazard

`vfs/file.go` line 261 (verified) discards the error of `NewObject(newPath)`:

```go
dstOverwritten, _ := d.Fs().NewObject(ctx, newPath)
newObject, err = operations.Move(ctx, d.Fs(), dstOverwritten, newPath, o)
```

If that lookup times out, `operations.Move` believes the destination is absent and skips
deleting it. Drive allows two files with one name, so the move would create a duplicate.
That is likely while the breaker stays closed: rule M3 under throttling, or the first
call of an outage.

**Mitigation (chosen): an "unknown destination" set in `boundedFs`.**

- When `NewObject(p)` ends with an unreachable-class or timeout error, `p` is added with
  the current time.
- `Move(src, p)` and `Copy(src, p)` to a path in the set fail with `ErrDriveUnreachable`
  (`EIO`).
- An entry is removed by a successful `NewObject(p)` (found or not found) and expires
  after 2 × `call_timeout`. The set is capped at 64 entries, oldest dropped.
- Cost: a map and a mutex, no extra Drive call.

As built (`remote_unknowndest.go`): the check is in `boundedFs.Move` and `boundedFs.Copy`
only; `DirMove` has none. With `call_timeout: 0` the expiry is 2 × the default (10 s).
The alternative, a fresh `NewObject` before every `Move`, is in section 12. An
integration test covers the case (section 10).
Since #308 `NewObject` is sometimes answered from a fresh listing instead of Drive (5.10);
a path in this set is never answered that way.

### 5.6 rclone options for the desktop process

`prepareRclone` (`mounter_rclone.go`) already sets rclone's process-global options for
desktop mode only. D2 adds, through `fs.GetConfig(ctx)` after `GlobalOptionsInit`:

| rclone option | rclone default | Desktop value | Why |
|---|---|---|---|
| `ConnectTimeout` (dial and TLS handshake) | 60 s | 5 s | an abandoned call caught in the OAuth refresh loop holds the token lock for 5 × this |
| `Timeout` (response headers, and a read or write stall on a connection) | 5 min | `remote.idle_timeout` (30 s) | the only bound on a stalled download or upload stream (G3) |
| `LowLevelRetries` | 10 | 3 | keeps retries on Google rate limits (`rateLimitExceeded`, 5xx) but caps an upload try at 9 attempts instead of 100 |

As built (#267, `applyNetworkOptions` in `mounter_rclone.go`): `prepareRclone` sets all
three, and only `homedrive mount` runs it, so NAS mode keeps rclone's defaults. A
`remote.idle_timeout` of 0 selects the 30 s default.

### 5.7 The Q13 additions in `GuardFs`

**`IssueTable`** (new file `issues.go` in `internal/desktop`):

- API: `Record(path, code, op string, err error)`, `Clear(path)`,
  `ClearPrefix(dir)` and `Lookup(path) (Issue, bool)`. `Issue` holds
  `{Code, Op, Since, Tries, Message}`. `ClearPrefix` drops `dir` and everything below it
  (`dir + "/"`, so `dd` is not touched by `d`) and calls the edit hook once per entry
  removed.
- Storage: an LRU of 1,000 paths (`container/list` plus a map, mutex-guarded); the oldest
  entry is dropped. `Since` is the first failure of the current streak, `Tries` counts
  consecutive failures.
- `Message`: `err.Error()` with URL query strings removed, cut at 256 bytes on a UTF-8
  boundary. It never contains file content (AGENTS.md). Drive error text can contain
  file IDs; the message is served only over the per-user socket (nautilus-extension.md
  section 6.6.1).
- Wiring, as D4 planned, in a wrapper around D4's `Put` and `guardObject.Update` bodies
  and `guardObject.Open`:
  - a failed upload records `upload_failed` (op `upload`), a successful one clears;
  - a failed `Open` records `download_failed` (op `download`), a successful one clears;
  - a successful `Move` or `Remove` clears the source path (`GuardFs.forget`);
  - a successful `DirMove` clears the source folder and everything below it, and a
    successful `Purge` the purged folder (`ClearPrefix`, next to the fingerprint tables'
    `delPrefix`; #292 item 5). `Rmdir` clears nothing: it only removes an empty folder.
- **Not recorded** (principal decision): an `Open` refused at once with
  `ErrDriveUnreachable`, and a caller cancellation (classifier rule 2). During an
  outage, every uncached access would otherwise create an entry and a feed record.
  `drive.reachable` already says why.
- Exposed in `POST /v1/status` through a new optional `status.IssueSource` (one method,
  `Issue(path) (status.Issue, bool)`). The source reports feature token
  `transfer_errors`. **Merge rule, as built** (`mergeIssue` in `status/status.go`, #292
  item 6). `upload_retrying` comes from the queue snapshot (an attempt has started and
  none is running); `tries` always comes from the snapshot.
  - The snapshot says `upload_retrying` and the table holds `upload_failed`: the code
    stays `upload_retrying`; `since` and `message` come from the table.
  - The snapshot says an upload is in flight and the table holds `upload_failed`
    (a retry running after a failure): the item shows `upload_retrying`, with `since`
    and `message` from the table. It does not flip to `upload_failed` until the item
    leaves the queue.
  - The table holds anything else (`download_failed`): never merged into an upload
    issue. With a queued retry, the item shows `upload_retrying` with no `since` or
    `message`; with no retry waiting, the table's entry is shown as is.
  - No upload issue in the snapshot: the table's entry is shown as is.
- Each `Record` or `Clear` that changes the table emits `feed.Emit(path, KindItem)`
  (`ClearPrefix`: one per entry removed).

**Accepted limits of the table** (from the review of #295, #260; none is fixed):

- **A dirty file that is renamed or deleted before its first upload keeps its
  `upload_failed` entry.** The VFS has no remote object for such a file, so it makes no
  remote `Move` or `Remove` and `GuardFs.forget` never runs. The entry stays until LRU
  eviction (1,000 paths). Effect: a new file created later at that old path shows the
  stale `upload_failed` (with the old `since`) until its own upload succeeds, which
  clears it; on its first attempt the snapshot's `upload_retrying` takes that stale `since`
  and `message`. A folder rename or purge clears such entries (`ClearPrefix`); a single file
  does not. Accepted because the cost is one 256 B entry and a wrong badge on a path the
  user reused; clearing it would need a hook in the VFS, which has none.
- **An LRU eviction emits no feed record.** `Record` drops the oldest entry when the table
  is full and does not call the edit hook for it, so Nautilus keeps the old emblem until
  it queries that path again. Accepted: it needs more than 1,000 failing paths at once.
- **Privacy: error text can hold personal data.** `googleapi` error bodies can contain an
  email address in permission errors. The message is cut at 256 B and stripped of URL
  query strings, and it is served only on the control socket, which is `0600` in a `0700`
  directory with a peer-UID check (`control/server.go`). The table adds no log line and
  nothing goes to MQTT.

**Feed and pin setters (D2 adds them).** D4 has no change-feed setter (its principal
decision P2: no feed records for conflict copies). D2 adds
`GuardFs.SetFeed(*feed.Feed)` and `GuardFs.SetPins(changeNotifier)`.
`changeNotifier` is a one-method interface that `pins.Service` satisfies. `run.go`
calls them after `installFeed` and after the pin service starts. Before that, the sinks
are nil and skipped.

**`ChangeNotify` tee** (D4's `notifyRelay`, `guardnotify.go`). The relay function handed to
the inner `ChangeNotify` becomes, in this order:

1. `feed.Emit(path, kind)`, where `kind` is `KindSubtree` for `fs.EntryDirectory` and
   `KindItem` otherwise (both verified in `feed/ring.go`);
2. `pins.NotifyChange(path)`;
3. the stored VFS callback, unchanged.

All three are non-blocking (verified: `pins/pinner.go` lines 137-145, `feed/feed.go`
lines 94-117). Feature token `remote_changes`.

**D4's `Inject` does not go through the tee.** `Inject` only invalidates the VFS listing
for D4's own copies. Drive reports the same copy through the change poll, which the tee
records. Teeing `Inject` too would double-record and would reverse D4's P2. So `Inject`
keeps calling the stored VFS callback directly.

**`Remove` records.** On success:

- `guardObject.Remove` emits `feed.Emit(path, KindItem)`;
- `GuardFs.Rmdir` and `GuardFs.Purge` emit `feed.Emit(dir, KindSubtree)`.

Failures record nothing in the feed. No `delete_failed` issue code exists in the
extension's list, so none is proposed.

**Feature tokens.** `GuardFs` implements `control.MountContributor` for
`transfer_errors` and `remote_changes`. Each is listed only when its sink (the table or
the feed) is wired. `boundedFs` contributes `drive_reachable`.

### 5.8 `.Trash-*` at the mount root (conditional, per #177)

**Evidence so far.** No D1 measurement of "Move to Trash" exists in the repository's
documents: desktop-mode.md lines 515-526 still say "to be measured in D1". This run could
not read the #176 comments or PR #182.

*Inferred* from the freedesktop.org trash rules GLib follows (also used by NAS mode,
README.md lines 285-298): for a file outside the home filesystem, GLib uses
`$topdir/.Trash/$uid` only if an admin created it with the sticky bit; otherwise it uses
`$topdir/.Trash-$uid` and creates it. On a FUSE mount, `$topdir` is the mount point. If
that happens here, every trashed file moves into a folder **on Drive**: still in quota,
outside Drive's own trash, and visible to every other client.

**Decision (principal):** honour #177's conditional.

1. **First, measurement M2 (child C0)** on an isolated instance (AGENTS.md "Live testing
   on a dev host"; never the live agent's mount). Run `gio trash <file>` on a file in the
   mount; it uses the same GLib code as GNOME Files' "Move to Trash". Record whether
   `.Trash-<uid>` appears at the mount root on Drive, and what the command returns. Then
   try again with the `x-gvfs-notrash` mount option passed through `mountlib` options.
   Record whether `fusermount3` accepts it and whether GLib then refuses to trash on
   the mount *(not established; this is what M2 settles)*.
2. **If `.Trash-<uid>` is not created**, close the item on #177 with that evidence.
3. **If it is created**, build the guard (child C8). The cheaper form wins:
   - if `x-gvfs-notrash` works, add it to `mountOptions` (one line plus a test);
   - otherwise `GuardFs` hides `.Trash` and `.Trash-<digits>` in root listings, answers
     not-found for them, and refuses `Mkdir`, `Put`, `Move` and `DirMove` to those root
     names with `fs.ErrorPermissionDenied`, which mount2 maps to `EPERM` (for a file `Put`,
     only when the write-back runs it; see "As built" below). These are the
     names NAS mode already excludes (README.md line 294). GLib then cannot create its
     trash directory, and GNOME Files offers "Delete permanently", which goes to
     Drive's trash (`use_trash`) *(inferred; M2 re-run confirms)*.

**Built (#262).** #254 measured that `.Trash-<uid>` is created and that `x-gvfs-notrash` does
not reach GLib. From source, go-fuse mount2 cannot do better: its options go to
`fusermount3 -o` (or the `mount(2)` data string), and only util-linux `mount(8)` writes
`x-*` options to `/run/mount/utab`. So `trashguard.go` implements the hide-and-refuse form:
root listings omit the names, lookups below them are not-found, and `Mkdir`, `Put`, `Move`,
`Copy` and `DirMove` into them return `fs.ErrorPermissionDenied` (mount2 `translateError`:
`fserrors.Cause`, then EPERM). Existing folders on Drive are hidden, never deleted. What GNOME
Files shows is not established until a manual check.

**As built, which refusals are synchronous.** The refusal reaches the caller at once only
where the VFS calls the remote at once:

- `mkdir` of a root trash name: `Dir.Mkdir` calls `Fs.Mkdir`, so the caller gets `EPERM`
  (`TestTrashGuard_OnRealVFS`);
- renaming a folder to such a name: `Dir.Rename` calls `operations.DirMove`
  *(read in rclone v1.76.0 `vfs/dir.go`; not run)*.

It is **not** synchronous for files. `touch <mount>/.Trash-<uid>` succeeds: the VFS creates
the file in its cache and calls `Put` only when the write-back uploads it. There
`GuardFs.Put` returns `errTrashRefused`, which `recordUpload` records as an `upload_failed`
issue (the refusal is recorded before `Put` returns, #296); the item stays dirty in the
cache and the write-back keeps retrying. Each retry costs one `Record` and one feed record
(at most about 12 an hour), and every unmount waits the full `flush_timeout` (30 s) for the
dirty item and logs "uploads still pending". GNOME's own trash flow uses `mkdir`, which
is refused at once, so this needs a deliberate `touch`. Moving an
already-uploaded file to such a name reaches `Move` at once only when no writer holds it
open *(read in `vfs/file.go`; not run)*. GLib does not create a trash folder as a file, so
the guard works for it, but no document may promise `EPERM` for file creation. Nothing
creates a file at such a name on Drive.

### 5.9 Google files as link files (#302)

rclone reports a Google-native file as a file of size -1, which the VFS treats
as empty: the Doc opens as 0 bytes. Setting the Drive option
`export_formats=link.html` (a connection-string option added to the remote name
by `withLinkExport`, so it applies to the `homedrive mount` remote only) makes
the backend list each such file as `<name>.link.html`, a small HTML redirect to
the document, of known size.

GuardFs shows these under Google's desktop-client suffixes
(`gdoclink.go`): `.gdoc.html` (document), `.gsheet.html` (spreadsheet),
`.gslides.html` (presentation), `.gdraw.html` (drawing), `.gform.html` (form),
`.gsite.html` (site), `.gmap.html` (My Maps), `.glink.html` (any other type).

- **Recovering the type.** The backend gives a link object the MIME type
  `application/x-link-html` (not the Google type), and the Google type is not
  kept anywhere else on it. The redirect URL is the file's `webViewLink`, whose
  path names the type (`docs.google.com/document/`, `/spreadsheets/`,
  `/presentation/`, `/drawings/`, `/forms/`, `sites.google.com`,
  `google.com/maps/d/`), so `linkSuffix` reads it from the content, which the
  backend holds in memory (no Drive call). An unknown URL gives `.glink.html`.
  Reading `Metadata()` instead would be authoritative (`content-type`), but it
  costs one Drive call per file, or makes every listing fetch the metadata
  fields (owners, permissions, properties) of every file.
- **Names, both ways.** `List` and `ListR` rename link objects (`mapEntries`):
  the object keeps the backend's object as `inner` and the shown name in
  `guardObject.shown`, which `Remote()` returns. `NewObject` maps a shown name
  back to `<name>.link.html` (`newLinkOrFile`), and checks the suffix is the
  file's own. `Move` maps the destination back the same way (`linkMoveTarget`);
  the backend then renames or moves the Google file to the stem of the new name.
  `Remove` goes to the backend as is and sends the Google file to the Drive
  trash (`use_trash`, the Drive default).
- **Renames keep the suffix.** `Mercer.gdoc.html` to `Notes.gdoc.html` renames
  the Doc to `Notes`. A rename to a name with another suffix (`Mercer.txt`,
  `Mercer.gsheet.html`) is refused with EPERM: treating it as the Doc's name
  would leave the VFS holding a name the listing never shows, and a type cannot
  change.
- **No shadowing.** An ordinary file always keeps its name. If a Google file's
  shown name is the name of an ordinary file in the same directory, it is shown
  as `<name>.link.html`; if that is taken too it is left out of the listing,
  with a warning in the log. `NewObject` resolves a name the same way.
- **Writes are refused.** `guardObject.Update` returns an EPERM error for a link
  file (recorded in the issue table like any refused upload), `SetModTime` is a
  no-op, `Put` and `Move`/`Copy` refuse a destination that ends in one of the
  Google suffixes, and `Copy` of a link file is refused. The VFS has no hook
  before a write, so a write to a link file succeeds in the cache and fails at
  upload, like a write below a root trash folder (5.8).
- **Limits of rclone 1.76.** The backend hides every type missing from Drive's
  `about.exportFormats` (Docs, Sheets, Slides, Drawings and Apps Script are in
  it; forms, sites and My Maps are not, as far as the source shows), even with
  a link export. Those suffixes are mapped, but such files will not appear until
  the backend lists them. `ChangeNotify` reports a changed Google file under its
  plain name, so the VFS refreshes the parent directory rather than that entry.

### 5.10 Answering a move's destination lookup from a listing (#308)

`File.rename` (rclone v1.76.0, `vfs/file.go` line 261, see 5.5) makes two Drive calls in
series, and the FUSE call waits for both: `NewObject(newPath)` (a `files.list` by name) to
learn whether the destination exists, then `Move` (a `files.update`). Measured on
0.2.0~rc4: 1.0 to 2.0 s per file moved or renamed, with one HTTPS round trip at 0.24 to
0.54 s. `GuardFs.NewObject` now answers `fs.ErrorObjectNotFound` without asking Drive when
`destFree` holds (`guardfree.go`, `guardnames.go`). Every other case is the call it was.

**Who calls `NewObject` on the GuardFs (verified in rclone v1.76.0).** `File.rename`;
`vfscache.Item.reload` (dirty items, once, while the cache starts, before anything is
listed); `Item._ensure` when `item.o` is nil (a file being written, not yet on Drive).
`GuardFs` cannot tell them apart, so the rule has to be safe for all three. It is: the
second has no listing to rely on and so always asks Drive, and for the third "not found"
is Drive's answer too (an upload drops the folder's record before and after, so a name
GuardFs has just created is never answered free). The conflict check (`currentAt`) and
the link-file lookups call `g.remote.NewObject` directly and are not shortcut.

**What "fresh" means.** `destFree(p)` is true only when all of these hold:

1. The folder of `p` was listed through `GuardFs.List` at most 1 minute ago, and no name
   of that listing is `p`. The bound is the constant `destMaxAge` (1 min, the
   maintainer's decision on #308), applied as `min(dir_cache_time, destMaxAge)`: the
   mounter passes the VFS directory cache time (default 5 min), so the default bound is
   exactly 1 min and a shorter `dir_cache_time` would win. Why 1 min and not the cache
   time: a failed `changes.list` poll drops that interval's changes silently (condition
   4), so the age of the listing is the only real limit. The age counts from the start
   of the listing. `ListR` is not recorded (the VFS does not use it, and its batches do not say when a folder is
   complete).
2. Nothing was reported or written in the folder since. Every `ChangeNotify` path
   (`forward`) and every `InjectChange` drops the record of the folder that holds the
   path; a changed folder also drops its own record and those below it; a change at the
   root drops all. A listing during which any such event happened is not recorded
   (an epoch counter, checked when the listing ends).
3. The change feed is running: the VFS registered `ChangeNotify` and the poll interval it
   sent (`poll_interval`, default 30 s) is not 0. A change of interval, or the end of the
   poll, drops every record, since changes made while it was off are only reported after
   it is back.
4. Drive is reachable: the breaker (5.3) is closed, and no call failed as unreachable
   after the listing began (`lastError` is not after it). This stands in for "the poll
   failed", which GuardFs cannot see: `changeNotifyRunner` returns an empty page token
   on a `changes.list` error, so the backend logs it and fetches a new start token on
   the next tick (**verified**, `backend/drive/drive.go`). The changes of the failed
   interval are never reported, not just late. A failure that touches only
   `changes.list` therefore leaves the shortcut trusting a listing that the feed will
   not correct; the age bound is what ends it.
5. The unknown-destination set (5.5) does not hold `p` (or the Drive name of `p`). The
   Drive lookup is what clears an entry, so a held path is looked up. If that lookup fails
   again, the `Move` is refused exactly as in 5.5. `unknownDests` itself is unchanged.

Without `withBounds` (no breaker, no clock) the shortcut is off. The same holds when
`dir_cache_time` is 0 (no bound) and when the poll is off (`poll_interval` 0: condition 3
fails, whatever the bound).

**Writes GuardFs makes.** Before each call that can create a name (`Move` to `to` and to
the shown name, `Copy`, `Mkdir`, `DirMove`), the name is added to the folder's record, so
a batch (`mv a b c dest/`) keeps the short path for the other names and never answers
free for one just created. If the call fails the folder's record is dropped (a call that
timed out may still succeed on Drive). `Put` and every `guardObject.Update` drop the
folder before and after the upload, since a conflict resolution can add `<name>.old.<N>`
copies. `Rmdir`, `Purge`, `DirMove` drop the folders they touch; `DirCacheFlush` drops all.
Names freed by a move or a delete stay in the record, which can only cost a Drive call.

**Google link files (5.9).** The listing exposes shown names (`Budget.gdoc.html`) while
Drive's own are `Budget.link.html`, and the native file is named `Budget`. For each listed
entry the record keeps its name as reported, as shown, and for a link file its stem; the
name asked about is expanded the same way (`blockedNames`), and compared in lower case. So
a rename onto `Budget.gdoc.html`, `Budget.link.html`, `Budget`, or `budget.GDOC.html` is
never answered free. This is deliberately wider than Drive's matching: a false "taken"
costs one Drive call, a false "free" can make a duplicate.

**Bounds (memory, Target hardware).** At most 32 folders (least recently used dropped),
2048 names per folder (a larger folder is not recorded), 8192 names in all, each at most
255 bytes (a folder holding a longer name is not recorded). A link file counts for up to
3 names. Worst case 8192 names of 255 bytes plus about 50 bytes of string header and map
slot each: about 2.5 MB, reached only by a folder tree of names near the filesystem
limit. Typical names of 20 to 40 bytes: under 0.7 MB. Work per call is a map lookup under
a mutex; nothing runs while idle, and nothing is written to disk.

**Expected Drive calls per move.**

| Case | Before | After |
|---|---|---|
| destination listed lately, name free, feed up, Drive reachable | 2 | 1 (`files.update`) |
| any condition above fails, or name taken | 2 | 2 (as before) |

**Residual risk.** Someone else (another client, the web UI) creates the same name in the
folder on Drive between the listing and the move, and the change is not yet reported:
the move then leaves two files with one name. That window already exists today, between
the lookup and the `Move`, and is a few hundred ms. With the shortcut it is the time
between the listing and the move, bounded by:

- about `poll_interval` (30 s) plus Drive's own latency in publishing a change, while the
  poll works, since the next poll reports the change and drops the record;
- 1 minute (`destMaxAge`) at most otherwise, if a poll fails silently (see condition 4:
  those changes are lost to the feed) or Drive is slow to report.

So the window is a few hundred ms before this change, up to about 30 s while the poll
works, and at most 1 min in the worst case. The VFS itself shows the name as free for up
to `dir_cache_time` (5 min), so this is a tighter trust than the VFS's own. `TestDestShortcut_CreatedOnDriveAfterTheListing` pins the
behaviour: before the report the lookup answers "not found", after it Drive is asked.

**Not established.** The saving on real Drive has not been measured; the maintainer's
before and after figures (one file, three files) are pending. The expected figure is
about half the time per file, since one of two serial calls goes. Whether Drive treats
names case-insensitively in `NewObject` is not known; the comparison is case-folded to
be safe either way.

## 6. Alternatives considered

**A1. rclone options only** (`--contimeout`, `--timeout`, `--low-level-retries 1`). This is
the cheapest option, and the issue explicitly allows it. It loses on responsiveness: the
pacer escalation and the OAuth loop (section 4.2) ignore every option and every
context, so calls still wait 16 s or more each, and a multi-call rename still takes
minutes. Section 4.3 has the evidence. The options are kept as a complement (5.6).

**A2. Per-call `context.WithTimeout` only, no goroutine.** This is simpler and leaves no
abandoned goroutines. But the caller waits until rclone notices the cancellation, and
rclone notices only after the pacer token and the token lock. That brings back waits of
17 s or more per queued call, and up to 30 s behind the OAuth lock. It loses on the
responsiveness driver. Its strength, no extra goroutines, is mostly recovered by the
cap and the breaker.

**A3. A connectivity monitor** (periodic lightweight request, `EIO` for everything while
it says "down"). This gives the most predictable UX, and `drive.reachable` is always
fresh. It contradicts the desktop-mode.md section 8.4 decision ("no connectivity
probe"), costs traffic and wake-ups on an idle laptop, and still needs per-call
deadlines for the first calls of an outage. The breaker gets the same fast failure from
real calls only.

**A4. Bound in the FUSE layer** (a timeout around each mount2 node operation). This would
catch the downloader's 55 s residual too. But mount2 is rclone's package (`cmd/mount2`).
Wrapping it means forking the node types, and an abandoned VFS operation would keep
holding VFS locks such as the directory mutex, so the next operation on the same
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
  the next change poll. A user who retries `mkdir` may meet `EEXIST`. The duplicate-name
  case of rename is closed by 5.5; a retried `mkdir` normally finds the first folder
  through the backend's path lookup *(inferred)*.
- **False `EIO` on a slow but working link.** With 5 s, a metadata call that
  legitimately takes longer fails and is not retried by the VFS, for example when
  Google throttles hard enough that the pacer sleeps 8-16 s between tries. Rule M3
  keeps such moments from opening the breaker, but the single call still fails. The
  trial's healthy timings (0.1-1 s) leave margin, and the value is configurable.
- **Server-side copies of large files** during D4 resolutions may time out and converge
  through copy reuse, occasionally with one extra `.old.<N>` copy (5.2).
- One goroutine per remote call (microseconds each; negligible next to an HTTPS round
  trip) and up to 16 abandoned ones during an outage.

Harder to change later:

- The class table (5.2) becomes the contract D4 and D5 rely on. A new `GuardFs` method
  must pick a class. The method-coverage test (section 10) enforces it.
- An rclone upgrade can change the pacer, the token loop, `vfs/file.go`'s rename, or
  `translateError`. The version-pinned tests (section 10) catch the pacer reset and the
  errno mapping. The others change how long abandoned calls live, not the caller's
  bound.

## 8. Cross-cutting concerns

- **Security.** No new listener, no new credential handling. Error messages in
  `IssueTable` lose their URL query strings and are capped at 256 B. They are served
  only on the peer-checked Unix socket. A revoked token is not mistaken for an outage
  (classifier rule 7).
- **Privacy.** Paths and error text stay local (socket, journal). Nothing new goes to
  MQTT in D2.
- **Observability.** slog JSON only:
  - INFO on each change of reachability;
  - DEBUG per remote call (`op`, `path`, `class`, `duration_ms`, `outcome`);
  - WARN when the abandoned-call cap is hit, at most one line per minute.
  No Prometheus metrics in D2 (principal decision).
- **Failure modes.**
  - A hanging Drive is bounded (5.2), and pile-up is capped (5.2).
  - A late success closes the breaker (5.3), and its resources are released.
  - Uploads cannot pin the probe slot (5.3).
  - A stall after the first byte waits about `idle_timeout` + 55 s (4.4).
  - The write-back keeps retrying (5.4).
- **Rollout and migration.** Desktop mode is pre-release, so there is no data migration.
  The cache layout is unchanged: `boundedFs` forwards `Name`, `Root`, `String`,
  `Precision` and `Hashes` like D4's `GuardFs`, so `fs.ConfigString` and fingerprints are
  identical, and D4's test pins this. The new config keys are optional with defaults.
  To turn bounding off for diagnosis, set `remote.call_timeout: 0`: the helper then calls
  through directly, while the breaker and reachability still run.
- **NAS mode.** Not affected. All code is in `internal/desktop`, and the rclone options
  are set in `prepareRclone`, which only `homedrive mount` runs.

## 9. Impact on existing conventions

- **desktop-mode.md section 8.4, "no connectivity probe".** Bent: the breaker sends no
  traffic of its own, but it keeps a reachability state and fails calls from it, and an
  upload under an open breaker makes one `NewObject` it would have made anyway. It is a
  cache of the last result, not a monitor (section 13, Q2).
- **desktop-mode.md section 8.4** says the bound comes from `GuardFs` "or" rclone
  options. This design uses both, and shows the options alone are not enough.
- **D4's bypass rule.** `boundedFs` exposes `PutUncheckeder`, which `GuardFs` must not.
  It is safe because only `GuardFs` holds `boundedFs`, and the VFS never sees it. A test
  asserts that `GuardFs.Features().PutUnchecked` stays nil.
- **rclone allow-list.** No new package. `boundedFs` uses `fs` (and `fs/hash`, approved
  with D4, for `Hashes`/`Hash`). It avoids `fs/fserrors`, `fs/list` and `lib/pacer`: the
  classifier uses the standard library, and `List` is built on the inner `ListP` with a
  local callback. Tests may import `lib/pacer` and `fs/fserrors`, which the CI grep
  excludes.
- **Code conventions.** Files under 500 lines, functions under 80 lines, slog JSON,
  `%w`, `Err` sentinels, table-driven `TestXxx_Case`, fakes only.
- **AGENTS.md "Target hardware".** Bounded goroutines (16), bounded tables (1,000 × 256 B
  for issues, about 400 KiB worst case as nautilus-extension.md section 6.8 budgets;
  64 entries for unknown destinations), no polling of its own.

## 10. Confirmation

**Unit tests** (no Google, no FUSE, injected clock; D4's `fakeDriveFs` from #245 gains hang
and fail switches):

- `TestBoundedCall_*` (table): fake inner that hangs, fails with each classifier shape,
  succeeds late, or succeeds. Expected:
  - a timeout error at exactly `call_timeout` on the fake clock;
  - `ctx.Err()` returned unwrapped when the caller cancels;
  - the abandoned count going up and down;
  - the cap returning `ErrDriveUnreachable` without starting a goroutine;
  - a late `Open`'s `ReadCloser` closed;
  - a `ListP` callback after the deadline not forwarded.
- `TestClassify_*` (table), including at least: `*url.Error{Err: context.Canceled}`
  (neutral); `*url.Error` around a plain `invalid_grant` error (reachable);
  `*url.Error` around a `*net.OpError` with ECONNREFUSED (unreachable); a DNS error; a
  response-header timeout (unreachable); a Google API 404 and 403 (reachable).
- `TestBreaker_*`:
  - opens on an unreachable-class result;
  - fails fast while open, with one probe per interval;
  - releases the probe slot at `call_timeout`;
  - an upload never holds the slot and probes with `NewObject`;
  - closes on a late success;
  - stays closed on a timeout preceded by a reachable result within `call_timeout`
    (rule M3);
  - never opens on a Google API error.
- `TestBoundedFs_EveryMethodBounded`: a fake `fs.Fs` and `fs.Object` whose every method
  blocks until its context is done **and** then ignores it for 1 h. Each method of
  `GuardFs` and of its objects is called through the real `GuardFs`-over-`boundedFs`
  stack and must return within its class bound. Listed exceptions are the local class,
  `ChangeNotify`, and the upload class, which must return as soon as the breaker is
  open. This is the test for "no method calls the backend directly".
- `TestBoundedFs_Features`: `PutUnchecked`, `Shutdown` and `CleanUp` present on
  `boundedFs`; `PutUnchecked` absent on `GuardFs`.
- `TestUnknownDest_*`: a timed-out `NewObject(p)` makes `Move(…, p)` fail; the entry
  expires and is cleared by a successful lookup.
- `TestSentinel_NotCanceledNotFsError`: `errors.Is(err, context.Canceled)` is false, and
  `fserrors.Cause(err)` is none of mount2's mapped values.
- `TestPacer_CancelResetsSleep` (version-pinned to rclone v1.76.0). It builds
  `fs.NewPacer` with `pacer.NewGoogleDrive`, escalates it with paced calls returning
  `(true, ECONNREFUSED)`, then makes one call returning `(false, context.Canceled)`, as
  drive's `shouldRetry` does for a cancelled context (`drive.go` line 942). It asserts
  that the next call does not wait for a token. The drive half (line 942) is checked by
  review on each rclone bump.
- `TestIssueTable_*`: LRU eviction, 256 B UTF-8 cut, query strip, clear on success, no
  record for `ErrDriveUnreachable` opens.
- `TestNotifyRelay_TeeOrder`: the chaining test of Q13. A recording fake checks the
  order feed, then pins, then VFS callback, and `KindSubtree` for directories.
  `Inject` does not reach the feed.
- `TestRemoveRecords_*`.

**Integration** (real `vfs.New` over `GuardFs` and `boundedFs` on a fake Drive, `hangDrive`, which
models Drive's object type assertions; D4's #248 wraps the local backend), with the
hang switch:

- With the switch on, each of these through the VFS API returns an error within
  `call_timeout` + 1 s of wall time, and the error is not `ENOENT`-class: an uncached
  read, a `ReadDir` of an unlisted directory, `Mkdir`, `Rename` and `Remove`. A short
  `call_timeout`, such as 300 ms, keeps the test fast.
- A cached read and a listed directory still succeed in under 100 ms.
- **Rename over a hanging lookup:** the destination exists on the fake, `NewObject` of the
  destination hangs, and `File.Rename` returns an error. The fake then holds exactly one
  object at the destination name.
- A dirty file stays queued and uploads after the switch turns off, with no other
  activity on the mount.

**Measurements** (maintainer or a dispatched agent, isolated instance, not CI):

- **M1**: replay the section 3 trial matrix under `homedrive mount`, with rclone and
  `GuardFs` at DEBUG, first with the dead-proxy method, then with a proxy that accepts
  connections and never answers (dropped packets) and a token whose expiry is set in the
  past. Record per operation the wall time and the time in pacer waits and token
  refreshes, and the recovery time after the proxy comes back. This settles the split
  of section 4.2, the recovery bound of 5.3 and the OAuth error chain.
- **M2**: the trash measurement of section 5.8 (child C0).

**Results (2026-12-09, #263).**

- **M1 was not run.** It needs real Drive, a dead-proxy setup and an expired token, and
  is on the maintainer's checklist. The split of the trial's 150-543 s between pacer
  sleeps and token refreshes (4.2), the recovery bound with dropped packets (5.3) and the
  OAuth error chain stay *not established*.
- **What C4 measured instead** (#258, PR #283; `TestRcloneVFS_*` in
  `remote_rclone_test.go`): rclone's real VFS (cache mode full) over `GuardFs` and
  `boundedFs`, over a fake Drive whose calls hang, wall clock, `call_timeout` 300 ms. This
  tests the wrapper, not Drive or the network. Re-run on 2026-12-09, one sample each:

  | Operation under a dead remote | Time to error |
  |---|---|
  | uncached read | 303 ms |
  | `ReadDir` of an unlisted folder | 300 ms |
  | `Mkdir` | 301 ms |
  | rename (destination lookup hangs) | 301 ms |
  | delete | 301 ms |

  The error is `ErrRemoteTimeout` or, once the breaker is open, `ErrDriveUnreachable`:
  neither is `ENOENT`-class. A cached read and a listed folder keep answering during the
  outage, and a dirty file written during it uploads after recovery. With the object
  wrapper removed the outage test hangs (C4's mutation check). The bound is `call_timeout`
  (5 s by default), not 300 ms; real timings depend on Drive and are M1's.
- **Size:** C4 added 65,536 B (+0.26%) to the arm64 binary (#258). No other D2 child
  reported a measured memory or CPU figure.

**Review questions:**

- Does any `GuardFs` method reach the Drive `Fs` other than through `g.remote`?
- Does any sentinel wrap `context.Canceled` or an `fs.Error*`?
- Is every new method of `boundedFs` in the class table?
- Does `Inject` stay out of the tee?

## 11. Children (one PR each unless stated; each under ~700 lines)

D4's children are #244 (C1 cacheprobe), #245 (C2 GuardFs skeleton), #246 (C3
detect-only), #247 (C4 resolutions and events) and #248 (C5 integration).

| # | Title | Depends on | Size | Files | Verified by |
|---|---|---|---|---|---|
| C0 | M2 trash measurement on an isolated instance (`gio trash`, `x-gvfs-notrash`); result posted on #177 | none (a D1 build) | no PR | none | the #177 comment decides C8 |
| C1 | rclone options for desktop (`ConnectTimeout` 5 s, `Timeout` = `idle_timeout`, `LowLevelRetries` 3); config keys `remote.call_timeout` (5 s; 0 disables, else 1-120 s) and `remote.idle_timeout` (30 s, ≥ `call_timeout`) | none (can land before D4) | ~120 | `config.go`, `mounter_rclone.go` (+ tests), the `desktop.yaml` example | config table tests; `fs.GetConfig` values after `prepareRclone` |
| C2 | `call` helper, abandoned cap, classifier, breaker (probe slot, upload rule, rule M3), reachability state, clock | none (no wiring) | ~450 | `remote_call.go`, `remote_classify.go`, `remote_health.go` (+ tests) | `TestBoundedCall_*`, `TestClassify_*`, `TestBreaker_*` |
| C3 | `boundedFs`: `fs.Fs` methods and features (incl. `PutUnchecked`, `Shutdown`, `CleanUp`), `ListP`-based listing, sentinels, unknown-destination set, wiring as `g.remote` | C1, C2, #245 | ~550 | `remote_bound.go`, `remote_unknowndest.go` (+ tests), `guardfs.go` constructor, `mounter_rclone.go` | `TestBoundedFs_Features`, `TestUnknownDest_*`, sentinel test, the `fs.Fs` half of `EveryMethodBounded` |
| C4 | `boundedObject` (`Open` time-to-first-byte and late close; `Update`, `Remove`, `SetModTime`), the pinned pacer test, VFS integration tests | C3 | ~500 | `remote_boundobj.go`, `remote_rclone_test.go` (+ tests) | the `fs.Object` half of `EveryMethodBounded`; `TestPacer_CancelResetsSleep`; the integration list |
| C5 | `drive.reachable` in `/v1/mount`, `drive_reachable`, mount record on change | C3 | ~120 | `remote_health.go`, `run.go` (+ tests) | handler test: null before the first call, then true or false with times |
| C6 | `IssueTable`, `status.IssueSource` and merge rule, `transfer_errors`, item records | C4; #245 hard; land after #247 to avoid conflicts in `guardfs.go`/`guardobj.go` | ~300 | `issues.go`, `guardfs.go`, `guardobj.go`, `status/status.go`, `status_wiring.go` (+ tests) | `TestIssueTable_*`, status table tests |
| C7 | `SetFeed`/`SetPins` and `run.go` wiring, the `ChangeNotify` tee (Inject excluded), `Remove`/`Rmdir`/`Purge` records, `remote_changes` | #245 (independent of C2-C6) | ~250 | `guardnotify.go`, `guardfs.go`, `guardobj.go`, `run.go`, `feed_wiring.go` (+ tests) | `TestNotifyRelay_TeeOrder`, `TestRemoveRecords_*` |
| C8 | **Conditional on C0**: `.Trash-*` guard at the mount root, as the `x-gvfs-notrash` option or the hide-and-refuse form | C0 showing creation; #245 | ~20 or ~150 | `mounter_rclone.go` or `trashguard.go` (+ tests) | `TestTrashGuard_*`; C0 re-run shows "Delete permanently" |
| C9 | docs: desktop-mode.md edits (section 14), PLAN.md D2 tick, M1 results | C3-C7 (C8 if built) | ~80 | docs | review |

C0, C1 and C2 can start now; C7 can start as soon as #245 merges. C5, C6 and C7 are
independent of each other. Total about 2,350 lines including tests, plus C8 if built.

## 12. Decisions

**Principal decisions** (taken by the reviewer for the maintainer, 2026-12-06):

| Decision | Alternative | Why | How to reverse |
|---|---|---|---|
| `call_timeout` default 5 s | 10 s (revision 1) | #177 asks for "a few seconds"; rule M3 limits the cost under throttling | change the default in C1 |
| Trash: honour #177's conditional; M2 first (`gio trash`, `x-gvfs-notrash`), guard only if `.Trash-<uid>` is created, as its own child | unconditional guard | no dead code; the cheapest working form is chosen with evidence | build C8 regardless of C0 |
| No Prometheus metrics in D2 | timeout, abandoned and reachability metrics | not asked by #177; slog and `/v1/mount` suffice | add three metrics through `httpx.Metrics` |
| No `download_failed` for fail-fast `ErrDriveUnreachable` opens; `KindSubtree` for directory changes and removals | record every failed open; `KindItem` everywhere | no feed churn during an outage; the feed supports `KindSubtree` | drop the filter in `IssueTable` wiring; change the kind mapping |
| Children split so none exceeds ~700 lines (C3/C4 split) | one decorator PR | reviewability | merge C3 and C4 |

**Decisions this design takes that the maintainer may rediscuss:**

| Decision | Alternatives | Why this one | How to reverse |
|---|---|---|---|
| Goroutine + abandon per call | context only (A2) | rclone's pacer and token lock ignore the context (4.2) | replace `call`'s body with a direct call; tests stay |
| Breaker with real-call probes, uploads never probing directly | timeouts only; monitor (A3) | fast `EIO` after the first failure, bounded goroutines, no traffic, upload liveness | always probe (interval 0) |
| Rule M3: a recent reachable result keeps the breaker closed | open on any timeout | throttling is not an outage | remove one condition in `remote_health.go` |
| Listing bounded per batch | a total list deadline | big folders never cut | change the listing class |
| `Copy` (server-side) bounded at `call_timeout` | a longer bound for `Copy` (such as 6 × `call_timeout`) | one class for metadata; D4's copy reuse converges | add a `copy` class |
| Uploads: no total deadline | a stall watchdog in `GuardFs` | no caller waits; the connection idle timeout already bounds stalls | add a watchdog on the upload reader |
| Unknown-destination set for renames | a fresh `NewObject` before every `Move` (one extra call per rename, also covers a concurrent creator) | no extra Drive call; closes the verified `file.go:261` path | replace the set check with a lookup in `boundedFs.Move` |
| `LowLevelRetries` 3 for desktop | 1 (fail fastest); 10 (rclone default) | keeps rate-limit resilience, caps an upload try at 9 attempts | constant in C1 |
| `Inject` bypasses the tee | tee it | avoids double records and keeps D4's P2 | route `Inject` through the relay |

## 13. Open questions and what is not established

Open for the maintainer:

1. **Q1. `last_error` format**: an RFC 3339 time mirroring `last_ok` (proposed, for
   "unreachable since"), or a short message? The schema (`*string`) allows either, and
   nautilus-extension.md does not say.
2. **Q2. The breaker** bends desktop-mode.md section 8.4's "no connectivity probe"
   (section 9). Accept?
3. **Q3. Upload resume** (non-goal). When the breaker closes, `GuardFs` could call
   rclone's `vfs/queue-set-expiry` through `fs/rc` (already allowed in desktop code) to
   retry queued uploads at once instead of after up to 5 min *(inferred to work)*. Add it
   as a child of D2, or a later issue?
4. **Q4. `upload_failed` visibility.** The write-back never gives up, so a failing
   upload is nearly always `upload_retrying` in the snapshot. With the merge rule of 5.7
   (as built, including the in-flight case), `upload_failed` alone shows only after the
   item left the queue without success. Is that the intended reading of
   nautilus-extension.md section 6.7?

As built, Q1 is answered by the code (`last_error` is a time) and Q3 is not built: nothing
calls `vfs/queue-set-expiry`, so queued uploads retry on the write-back's own backoff after
Drive returns.

Not established, and what settles it:

- The per-operation split of the trial's 150-543 s (4.2): M1.
- The recovery bound with dropped packets and an expired token (5.3): M1.
- Whether an OAuth refresh network failure keeps its `*net.OpError` chain (5.3): M1.
- Whether GLib creates `.Trash-<uid>` on the mount, and whether `x-gvfs-notrash` passes
  `fusermount3` and stops it (5.8): C0.
- How long Drive takes for a server-side copy of a large file (5.2): observed in #248's
  integration runs or M1.

## 14. Edits for desktop-mode.md (applied in C9, #263; desktop-mode.md has the final wording)

- **Section 8.1** (topology): under `desktop.GuardFs`, replace "short remote timeouts:
  EIO instead of minute-long hangs" with "via `boundedFs` (D2): per-call deadline,
  breaker, reachability; see desktop-guardfs.md", and add "IssueTable, change-feed tee,
  deletion records (D2)". Replace "events to MQTT + audit log + store journal" with D4's
  actual sinks (audit log; MQTT in D5; no store journal, per desktop-conflicts.md
  section 6.3).
- **Section 8.4** (offline): replace "applied in `GuardFs` or via rclone's
  `--contimeout`/`--timeout`/`--low-level-retries` equivalents" with: "applied in
  `GuardFs` (desktop-guardfs.md): the trial's flags could not bound it, because the time
  goes into the Drive pacer's escalating shared sleep and the OAuth refresh loop, which
  ignore deadlines. Options are set too (`ConnectTimeout` 5 s, `Timeout` 30 s,
  `LowLevelRetries` 3)." Add: "`EIO` within `remote.call_timeout` (5 s), then
  immediately while Drive stays unreachable. A download that stalls after its first
  byte takes about 30 s + 55 s (rclone's downloader retry). `EIO` on a mutation does not
  prove it was not applied."
- **Section 8.8** (local trash): replace "Unverified and to be measured in D1 … (whose
  effect is the Drive trash)" with C0's result. If the folder was not created: "Measured
  on <date> (#177): GLib does not create `.Trash-<uid>` on the mount." If it was:
  "Measured on <date>: GLib creates `.Trash-<uid>` on the mount. D2 prevents it
  (`x-gvfs-notrash`, or hiding and refusing `.Trash` and `.Trash-<digits>` at the root,
  the names NAS mode excludes), so 'Move to Trash' falls back to 'Delete permanently',
  whose effect is the Drive trash."
- **Section 11** (phases), D2 bullet: "`GuardFs` bounded remote calls (`boundedFs`:
  deadlines, breaker), `EIO` within seconds (section 8.4); `IssueTable`, `ChangeNotify`
  tee, `Remove` records and `drive.reachable` (nautilus-extension.md Q13); the
  `.Trash-*` question measured and guarded only if needed (8.8). The `GuardFs` skeleton
  itself is built by D4 (#245). Design: desktop-guardfs.md, children C0-C9."
- **Section 12**: move the `.Trash-<uid>` handling from "settled by default" to answered,
  with C0's result.
