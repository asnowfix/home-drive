# Desktop mode D4: conflict handling (design, proposed, revision 2)

Status: **proposed**, revision 2 after review. Issue #179 (phase D4 of epic #147).
Base design: `desktop-mode.md` (sections 8.1, 8.4, 8.5, 8.7, 8.8, 11, 12).
Related: `nautilus-extension.md` (sections 6.3, 6.7, Q12, Q13), PLAN.md section
11, the `homedrive-conflict-resolution` skill. rclone source read: v1.76.0 (the
version `homedrive/go.mod` pins). There is no `docs/architecture/ARCHITECTURE.md`;
a `principal-documenter` run to produce one is still worth doing.

Marking: **verified** = read in the code (file and function cited); *inferred* =
reasoned, not run; **not established** = neither, with the test that settles it.

Revision 2 changes: atomic saves (B1), `Update` rebinding its own object (M1),
base snapshots on rename and touch (M2), the copy rule on every suffix prefix
(M3), the in-progress record replaced by reuse of an identical copy, local newer
now copies instead of moving (principal decision), no change-feed records in D4
(principal decision), children re-split.

## 1. The ask

When the VFS uploads a dirty cached file, homedrive must notice that Drive changed
the same file since the local edit started, then apply `newer_wins` with both
versions kept on Drive as `<path>` and `<path>.old.<N>`, without `.old.<N>`
chains. Today rclone silently uploads the local version over the newer remote one
(trial of 2026-11-15, desktop-mode.md section 3.2).

## 2. What rclone does today (verified)

- `vfs/vfscache/item.go` `Item._store` uploads with `operations.Copy(ctx,
  c.fremote, item.o, name, cacheObj)`: `fremote` is the `fs.Fs` given to
  `vfs.New`, `item.o` the remote object the item was last opened with (nil for a
  new file), `cacheObj` the local-backend object of the cache file.
- `fs/operations/copy.go` `updateOrPut`: with `dst != nil` and an in-place upload
  (Drive has no `PartialUploads`) it calls `dst.Update` and then sets
  **`newDst = c.dst`** (lines 221-225); with `dst == nil` it calls `f.Put`.
  `copy.verify` then compares size and common hash (MD5 for Drive) of `src` and
  `newDst`; **on a mismatch `removeFailedCopy` calls `newDst.Remove()`** (lines
  44-53, 362-367). `Item._store` then sets `item.o` to `newDst`, recomputes the
  item's fingerprint from it and calls `storeFn` (`File.setObject`).
- `backend/drive/drive.go` `Fs.Put` (2538): an existing object at the path is
  updated in place. Drive `Object.Update` writes **by file ID**.
- `item.go` `_checkObject` (919-926): a dirty item whose remote changed keeps its
  local content and **its old fingerprint**.
- `vfs/vfscache/writeback/writeback.go` `upload` (365-380): an error re-queues the
  item with a doubling delay capped at 5 min, **forever**. A write during an upload
  cancels and re-queues it (`WriteBack.Add`).
- Desktop mode hands the raw Drive `fs.Fs` to `mountlib.NewMountPoint`
  (`internal/desktop/mounter_rclone.go`). There is no `GuardFs`, and desktop mode
  does not use `internal/store` (pins live in `pins.json`).

## 3. Goals and non-goals

Goals:

- G1. Before every upload, compare the remote file with the version the local edit
  started from; a conflict exists only when both changed.
- G2. `newer_wins`, both versions on Drive. Local newer: server-side copy of the
  remote to `<path>.old.<N>`, then update `<path>` in place. Remote newer: upload
  the local content as `<path>.old.<N>`; the mount then shows the remote version.
- G3. No chains: no conflict on a file that is a `.old.<N>` copy of an existing
  file; `<N>` from `internal/oldsuffix.NextOldN`, free on Drive and in the cache.
- G4. The writeback never loops and rclone never deletes data because of a
  resolution.
- G5. `conflict.detected` / `conflict.resolved` recorded now (slog, audit log)
  with NAS mode's payloads, ready for D5's MQTT publisher.
- G6. NAS mode unchanged.

Non-goals:

- Retention or GC of desktop `.old.<N>` copies (PLAN.md section 11.5).
- A policy (`local_wins`/`remote_wins`) or suffix-format setting: desktop mode
  stays `newer_wins` and `.old.%d`, which the Nautilus extension assumes.
- Change-feed `item` records for conflict copies (principal decision 2: D2's
  `ChangeNotify` tee records the remote change anyway).
- Conflicts on directories, renames and deletes (synchronous, desktop-mode.md 8.4).
- rclone's own handling of a dirty file whose remote vanished from a listing.
- Google Docs: export, import, or preserving edits to exported Docs.
- D2's timeouts, `IssueTable`, tee, `Remove` records, `drive.reachable`.

## 4. Quality drivers

1. **No silent loss.** After a dirty file uploads over a remote change, both
   contents exist on Drive; a failure part way leaves both recoverable.
2. **No false conflicts on ordinary saves.** An editor's atomic save
   (temp file renamed over the original) of an unchanged remote file is a plain
   update, as it is today.
3. **Writeback stays finite**, and every `Update` leaves `dst` describing what is
   on Drive, so `copy.verify` passes and `removeFailedCopy` never fires.
4. **Pi-class budget** (AGENTS.md "Target hardware"): no persistent per-file state,
   no extra disk write per download; per upload at most one extra Drive metadata
   call and one read of a file of at most 64 KiB; bounded in-memory tables.
5. **Testable without Google**: a fake `fs.Fs`, and the local backend under a real
   VFS.

## 5. Fit, and the D2 dependency

**An architectural increment is needed, and it is the one desktop-mode.md section
8.1 planned: `desktop.GuardFs` between the VFS and the Drive `fs.Fs`.** Nothing
else sees the upload: rclone has no pre-upload hook and always uploads to
`fremote`.

**D2 conclusion.** D4 needs only the GuardFs *skeleton* (pass-through wrapper,
change relay, upload and `Move`/`SetModTime` interception), none of D2's scope.
D4 builds the skeleton; D2 adds its concerns on top. Phases are not reordered.

| D4 builds (owns) | D2 adds later, without changing D4's code paths |
|---|---|
| `GuardFs` / `guardObject`, constructor, wiring in `RcloneMounter.Mount` | a deadline per remote call: D2 replaces `g.remote` (the backend every GuardFs method calls) with a bounded decorator, so D4's extra calls inherit it |
| pass-through of features, object wrapping in `List`/`ListR`/`NewObject` | `EIO` mapping of timeouts |
| `notifyRelay`: stores the VFS callback, `Inject(path, type)` | the tee to the change feed inside `notifyRelay` |
| `Put`, `guardObject.Update`, `GuardFs.Move`, `guardObject.SetModTime` bodies | `IssueTable`, wrapped around `Put`/`Update`/`Open` |
| | `Remove`/`Rmdir` records, `drive.reachable` |

D2's upload deadline must allow large files. A deadline that fires between the
copy and the update of a local-newer resolution is safe (section 6.7).

## 6. Proposed design

### 6.1 Components

New code in `homedrive/internal/desktop` unless noted.

| File | Content |
|---|---|
| `guardfs.go` | `GuardFs`: pass-through, features, `Copy`/`DirMove` unwrapping, `Move` with base snapshot |
| `guardobj.go` | `guardObject`: pass-through under a `sync.RWMutex`, `rebind`, the rebased form (6.5.2), `SetModTime` hook |
| `guardnotify.go` | `notifyRelay` |
| `conflict_base.go` | base resolution (6.3), snapshot and transfer tables |
| `conflict_guard.go` | decision table (6.4) |
| `conflict_resolve.go` | resolutions (6.5) |
| `conflict_names.go` | `.old.<N>` choice and identical-copy reuse (6.6) |
| `conflict_events.go` | events and audit (6.8) |
| `cacheprobe/cacheprobe.go` (changed) | `Info` gains `Fingerprint string`, `Dirty bool` |
| `mounter_rclone.go` (changed) | wrap the opened `fs.Fs`; after `mp.Mount()`, give the guard `pathMeta` |

Shared packages are used, not changed: `internal/oldsuffix` and `store.Auditor`
(a JSONL writer over an `io.Writer`; no Bolt).

### 6.2 GuardFs skeleton

- `Name()`, `Root()`, `String()`, `Precision()`, `Hashes()` forward to `inner`.
  `fs.ConfigString`, the cache directories (`vfscache.New`: `vfs/<Name>/<Root>`,
  `vfsMeta/<Name>/<Root>`) and every `fs.Fingerprint` string stay **identical to
  today**, so existing caches and dirty items carry over and no clean item is
  dropped as stale at upgrade. A test pins both.
- Features: rclone's wrapper idiom, `(&fs.Features{<all booleans true>}).Fill(ctx,
  g).Mask(ctx, inner).WrapsFs(g, inner)`. GuardFs implements `Mover`, `DirMover`,
  `Copier`, `Purger`, `ChangeNotifier`, `DirCacheFlusher`, `Abouter`, `ListRer`,
  `Shutdowner`, `CleanUpper`; it does **not** implement `PutStreamer`,
  `PutUncheckeder`, `OpenWriterAter`, `OpenChunkWriter` or `fs.ObjectUnWrapper`,
  each of which would let an upload bypass `Put`/`Update`. A test asserts it.
- `guardObject` holds `inner` (identity) and `content` (nil unless rebased) under a
  `sync.RWMutex`; every method reads them under `RLock`, because the VFS reads
  `File.o` concurrently. `rebind(identity, content)` swaps them under `Lock`. It
  implements `fs.IDer` and `fs.MimeTyper`.
- Drive's `Move`, `Copy` and `DirMove` type-assert their own types
  (`drive.go:3087`, `2842`, `3205`), so GuardFs passes the inner object or Fs and
  wraps the result.
- `notifyRelay`: `GuardFs.ChangeNotify(ctx, fn, pollCh)` stores `fn` (atomic) and
  calls the inner `ChangeNotify` with a relay that calls `fn`. `Inject(path,
  fs.EntryObject)` calls the stored `fn`, which invalidates the parent directory
  listing (`vfs/dir.go` `Dir.changeNotify`, verified).

### 6.3 The base: what the local edit started from

The base of an upload of path `P` is resolved in this order:

1. **Snapshot** (in memory): the base GuardFs saved when it intercepted an
   operation or notification that precedes rclone overwriting the item's fingerprint (see below).
   Cleared when an upload of `P` succeeds. At most 1,024 entries.
2. **rclone's item fingerprint**, `Fingerprint` in `<pathMeta>/<P>`, read through
   `cacheprobe` (extended with `Fingerprint` and `Dirty`; `pathMeta` from
   `VFS.Stats()["diskCache"]["pathMeta"]`), when non-empty. A torn file (rclone
   rewrites it in place, `Item._save`) is re-read up to 3 times, 10 ms apart.
3. **Last transfer** (in memory): the fingerprint of the last version of `P`
   downloaded through `guardObject.Open` or uploaded by GuardFs. LRU of 4,096
   paths (*inferred* about 0.5 MiB). **Not** filled from `List` or `NewObject`:
   a listing shows the newest remote, which is exactly what the base must not
   follow. For a clean item, the last download is its cached content (rclone
   re-downloads after a stale fingerprint); a dirty item is always fully present
   (`_actualClose` calls `_ensure(0, size)`, item.go:776-781), so a dirty item
   causes no later download.
4. **No base**: the mtime rule of 6.4.

If `pathMeta` is not yet known (an upload in the first milliseconds after
`vfs.New`), `Put`/`Update` return a retryable error; the writeback retries.

Why each step exists (verified unless marked):

- **Atomic save (B1).** Editors and rsync write a temp file and rename it over
  `P`. `vfs/file.go` `File.rename` (255) does no remote operation for a file with
  no remote object; `vfscache.Cache.Rename` → `Item.rename` (1562-1582) sets
  `item.o = nil`, `_updateFingerprint` returns early for a nil object, and the
  temp's metadata (fingerprint `""`) is renamed over `P`'s. The upload then
  arrives at `GuardFs.Put` with no base in step 2. Step 3 normally has `P`'s
  last download or upload; step 4 covers a restart or an evicted entry.
- **Rename of a dirty file (M2).** `File.rename` calls `operations.Move`
  (file.go:261-262); Drive's `Move` builds the returned object from the API
  response (drive.go:3140), so it carries the current remote metadata, and
  `Item.rename` recomputes the fingerprint from it: a remote change made before
  the rename becomes the base in one step. `GuardFs.Move` therefore reads the
  source's metadata first; if `Dirty`, it stores the source's base as the
  snapshot of the destination path. `Item.rename` does not call `_save`, so the
  on-disk metadata may lag the in-memory one until the next save (**not
  established**; C5 confirmed it is stale, section 14; the snapshot makes it irrelevant).
- **Touch of a dirty file (M2).** `File.SetModTime` updates the cache item first
  (file.go:461-462, recomputing the fingerprint from `item.o`), then
  `_applyPendingModTime` calls the remote `SetModTime` by ID (494) and recomputes
  again (500-501). Drive's `SetModTime` updates only the object's modified date
  (drive.go:4305), so the MD5 part of the base survives, but the **remote winner
  gets the local touch time**, which skews `newer_wins`. `guardObject.SetModTime`
  therefore checks `Dirty`; if so it returns `fs.ErrorCantSetModTime`, which
  rclone treats as a no-op and clears the pending mtime (file.go:503). It takes
  **no** snapshot (confirm review, 2026-12-05): a touch changes neither the MD5
  nor rclone's fingerprint source, and `_store` applies a pending touch through
  `storeFn` before it clears `Dirty` (item.go ~674-682), so a snapshot taken
  there would outlive the upload and become a wrong base for the next edit. The
  new mtime is in the cache file and reaches Drive with the upload.
- **Re-open plus touch (#287).** If a dirty file is re-opened with I/O after the
  VFS listed a newer remote, `item.o` becomes the newer object (`_checkObject`);
  a later touch recomputes the item's fingerprint from it
  (`File.SetModTime` -> `Item.setModTime` -> `_updateFingerprint`, before GuardFs
  sees anything), and the remote's version would become the base. `_updateFingerprint`
  has two other callers: the end of a successful upload (correct) and
  `Item.rename` (the M2 snapshot above). Write and truncate never call it, so
  they keep the base (tests: `TestGuardRealVFS_AfterRelist`). **Fix:** GuardFs
  sees the remote change before the VFS re-lists. On a change notification for an
  object (from the Drive poll or `InjectChange`) it reads the item metadata of
  that path (one small file read; nothing for a directory notification or
  before the cache is attached), and if the item is `Dirty` and has no snapshot
  yet, it saves the base of `baseOf` as the snapshot. It skips the path only
  while an upload of it has just returned and rclone has not yet finished with
  the item (`_store` rewrites the fingerprint, then clears `Dirty`): a marker set
  when the upload returns ends when the item fingerprint equals the transfer
  record, when the item is clean, or after 5 s (at most 256 markers). Without
  it, a snapshot of the old fingerprint would make the next edit conflict with
  homedrive's own upload. The snapshot ends with the
  upload, like the rename one, and shares its 1,024-entry bound. **Residual
  loss:** a re-list that is not preceded by a notification (the Drive poll is
  failing, or `--dir-cache-time` expires first), then re-open with I/O, then a
  touch, still loses the base; so does a restart between the re-open and the
  upload when the touch has already saved the item metadata. Snapshots
  themselves are lost on restart; the item metadata covers that (section 14).

**Deviation from #179 (needs the maintainer's agreement, principal decision 3).**
AC 1 asks for a store journal written on download with `remote_id`. This design
uses rclone's item metadata plus two bounded in-memory tables. A journal would
have no entry for dirty items cached before D4, costs an fsync per downloaded
version, and must follow renames and evictions it cannot see. `remote_id` is not
needed: GuardFs compares with the object currently at `P` (6.4), so a replaced
file is caught by content and no upload goes to a stale ID.

**Comparing a base with the current remote.** Fingerprints are
`size[,modtime][,hash]` (`fs/fingerprint.go`); for Drive the hash is MD5. GuardFs
computes `fs.Fingerprint(ctx, cur, fastFingerprint)` with the VFS's
`FastFingerprint`. Equal: unchanged. Different: if both carry an MD5, changed only
when the MD5s differ (a touch-only remote change is not a content change, as NAS
mode's `remoteChangedSince`); else changed.

### 6.4 The upload decision

`GuardFs.Put(ctx, in, src)` and `guardObject.Update(ctx, in, src)` both call
`g.upload(ctx, dst, in, src)` (`dst` nil for `Put`), with `P = src.Remote()`:

1. **Copy rule (M3).** Apply `Matcher.TrimOne` repeatedly to `P`; if any prefix
   reached that way exists on Drive or in the cache, `P` is a conflict copy: no
   conflict check, plain upload (step 4's "plain" rows). `budget.old.2.old.1` is
   exempt when `budget.old.2` exists, even if `budget` does not. One `NewObject`
   per prefix, only for names that carry a suffix.
2. `cur := g.remote.NewObject(ctx, P)`. Errors other than not-found are returned.
3. `base` per 6.3.
4. Decide:

| `base` | `cur` | Result |
|---|---|---|
| any | Google Doc (MIME `application/vnd.google-apps.*`, size -1, no MD5) | pass through to `cur.Update`, which Drive refuses (`drive.go:4599`); not a conflict |
| none | not found | new file: inner `Put` |
| none | found, same MD5 as `src` | nothing to upload |
| none | found, `cur` modified more than 1 s after the cache file's ctime | **conflict** (the remote changed after the local content was written) |
| none | found, otherwise | plain update |
| set | not found | **delete-vs-modify** (6.5.3) |
| set | found, unchanged vs base | plain update |
| set | found, changed, same MD5 as `src` | nothing to upload |
| set | found, changed, different | **conflict** |

- *Plain update*: `curInner.Update(in, src)` by `cur`'s ID (not `dst`'s: `cur` is
  the file at `P` now), then `dst.rebind(cur, nil)`, or for `Put` return
  `wrap(cur)`.
- *Nothing to upload*: `dst.rebind(cur, nil)` or return `wrap(cur)`; `verify`
  passes because size and MD5 match.
- `src`'s MD5 is computed only when needed (sizes equal and a content question
  arises); the local backend reads the cache file once.

**The mtime rule for "no base" (B1), and why.** No base happens after a restart
or an evicted transfer entry, or for a name never transferred in this process
(both sides created it). Two alternatives were weighed: always a conflict (every
first atomic save after a restart moves a copy aside, against driver 2), or
always a plain update (a remote edit made while the local copy waited is
overwritten). The rule keeps atomic saves plain (the save is newer than the last
remote change) and treats the dangerous case, a remote edit after the local
write, as a conflict, which `newer_wins` then resolves for the remote. The miss
left: a remote edit made between the last remote sight and the local write, when
no base is known; Drive's revision history still holds it. Clock skew between
the desktop and Drive beyond 1 s shifts the rule (*inferred*).

The local write time is the cache file's **ctime** (`st_ctim`; desktop mode is
Linux only), not `src.ModTime`: tools that preserve mtimes (`rsync -a`, `cp -p`,
`tar x`, then a rename over `P`) carry an old mtime, which would turn an ordinary
overwrite into a conflict the remote wins (confirm review, 2026-12-05). Writes,
renames and `Chtimes` all bump ctime. Residual: Drive's `modifiedTime` is set by
the client, so a remote edit that carries an old mtime is missed.

Coverage note: the last-transfer record (step 3) is filled only by downloads and
uploads in this process. After a restart, cached and pinned files are served
without a download, so for them this rule, not step 3, is what keeps atomic
saves plain. The snapshot taken in `GuardFs.Move` is dropped when `P` is removed.

5. On a conflict, the winner is `newer_wins` on `src.ModTime` (the cache file's
   mtime: the last write, `Item._dirty`, or the user's `Chtimes`) against
   `cur.ModTime`, both truncated to the backend precision. Equal: local wins, WARN.

**Every `Update` outcome rebinds `dst` (M1).** Because `updateOrPut` verifies and
stores `c.dst` itself, an outcome that left `dst` describing the old object would
fail `verify`, and `removeFailedCopy` would delete by ID the file just written.
A unit test drives each outcome through the same steps as `copy.copy`
(`verify`, then `Remove` on mismatch) and asserts `Remove` is never called.

### 6.5 Resolutions

#### 6.5.1 Local newer (principal decision 1: copy, then update in place)

1. `oldPath` per 6.6 (or an identical copy reused, 6.6); emit `conflict.detected`.
2. Server-side copy: `g.remote.Features().Copy(ctx, curInner, oldPath)`. If `Copy`
   is nil or fails: ERROR log, audit error line, return the error; nothing changed.
3. `curInner.Update(in, src)` by ID: `P` keeps its Drive ID, shares, links and
   revision history; the remote version is also in that history.
4. `dst.rebind(cur, nil)` (or return `wrap(cur)` for `Put`). `Inject(oldPath)`;
   `conflict.resolved`; audit line.

If step 3 fails, the retry detects the same conflict and finds the copy made in
step 2 by its MD5 (6.6), so it updates without a second copy. It may emit a
second `conflict.detected` (accepted, minor m1).

#### 6.5.2 Remote newer

1. `oldPath` per 6.6; emit `conflict.detected`.
2. Upload the local content: inner `PutUnchecked` (Drive has it; inner `Put` for
   fakes) with `fs.NewOverrideRemote(src, oldPath)`. `PutUnchecked` never updates a
   file that appeared at `oldPath` meanwhile.
3. The writeback must see success and `verify` must pass (section 2). So `dst` is
   **rebased**: `dst.rebind(cur, copyObj)`; for `Put`, a new rebased object.

| Rebased method | Answers from |
|---|---|
| `ID`, `Remove`, `SetModTime`, `Update`, `Remote`, source of `Move`/`Copy` | `cur`, the winner at `P` |
| `Size`, `Hash`, `ModTime`, `Open` | `copyObj`, the local content now on Drive |

   `verify` passes; `Item._store` recomputes the item's fingerprint from `dst`,
   which now describes exactly the cached content, and the item is clean. A cache
   reset (ENOSPC) re-downloads from the copy, which matches. `GuardFs.Move` of a
   rebased object returns a rebased object again.
4. `Inject(P)`: the parent directory is re-listed on its next access;
   `_readDirFromEntries` calls `File.setObjectNoUpdate` with a fresh winner object
   (`vfs/dir.go:749`); the next open sees a different fingerprint on a clean item,
   removes it as stale and downloads the winner. If a listing slips between the
   injection and `File.setObject`, Drive's change for the new copy in the same
   directory invalidates it again within one poll interval.
5. `conflict.resolved`, audit line.

Accepted behaviour until the re-list (minor m2): the mount still shows the local
content at `P`, while `Remove` and rename act on the winner, so deleting `P` in
that window sends the winner to the Drive trash (the local content is safe in the
copy). A program with `P` open keeps reading the local content. **Not
established:** time from resolution to the winner being served; C5 measured 3 to 14 ms (section 14).

#### 6.5.3 Remote deleted or renamed while dirty

With a base and `cur` not found: keep the modified copy (NAS mode's #152,
`syncer/conflict_delete.go`). Inner `Put` creates a new file at `P`; then
`dst.rebind(new, nil)`. `conflict.detected` with resolution
`delete_vs_modify:keep_modified`, an audit `conflict` line, no copy, no
`conflict.resolved`. A renamed remote keeps its old content under its new name;
a deleted one stays in the Drive trash. Without the guard, Drive's update by ID
would write into the renamed or trashed file.

### 6.6 Naming `.old.<N>`

- `oldsuffix.New(oldsuffix.DefaultFormat)` and `oldsuffix.NextOldN(m, P, taken)`.
  The copy rule (6.4 step 1) leaves only plain paths and suffix-like names with no
  existing prefix, which `NextOldN` treats literally; the collapse of #66/#65 thus
  applies by construction.
- One `g.remote.List(parent)` per conflict; only names starting with the base leaf
  plus `m.Pre()` are kept. `taken(name)` is true if the name is in that set, in the
  cache (`cacheprobe.Lookup(name).State != None`, covering a dirty local file not
  uploaded yet), or reserved by a concurrent resolution in this process (mutex
  set, released at the end). This is #151's "free on both sides" for desktop mode.
- **Identical-copy reuse** (replaces revision 1's in-progress record): if a
  sibling `<base>.old.<K>` in that listing has the loser's size and MD5, it is the
  copy: no new copy is made, and `oldPath` is that name. This makes retries and
  restarts idempotent without state.

### 6.7 Failures and residual risk

- Copy or upload of the loser fails: error, item stays dirty, nothing overwritten.
- Local newer, update after the copy fails: retry reuses the copy (6.6).
- Remote newer, upload of the copy fails: retry recomputes; a completed copy is
  reused.
- **Abandoned Copy (D2).** If the server-side `Copy` of `keepRemoteAside` times out under
  D2's bounds, the call is abandoned but can still land on Drive after the reservation of
  `.old.<N>` is released; the retry recovers (`planOld` reuses an identical copy, and
  Drive's `Copy` replaces an object already at the destination), and only a narrow race
  can leave two objects with that name (#292 item 3).
- `pathMeta` unknown: retryable error. Metadata unreadable: next base source, WARN.
- **Residual (minor m3).** A remote change between `NewObject(P)` and the update
  is overwritten, as in NAS mode; Drive's revision history keeps it. Also the
  base losses of 6.3 and the "no base" miss of 6.4.

### 6.8 Events and records

| Record | D4 | Later |
|---|---|---|
| slog | INFO per conflict (`op=conflict`, `path`, `local_mtime`, `remote_mtime`, `winner`, `old_path`, `base_source`); WARN equal mtime, base fallback, skipped remote `SetModTime`; ERROR failed copy or upload | |
| audit | `<state_dir>/audit.jsonl` (0600, append) via `store.Auditor`: `{"op":"conflict","path","resolution","old_path"}`, errors via `LogError` | |
| events | `conflictEvents`: same method set as `syncer.Publisher`; topics `events/conflict.detected`, `events/conflict.resolved`; payloads as `syncer/conflict.go` and PLAN.md 9.2. D4 wires nil. | D5 wires the desktop MQTT publisher |
| change feed | none (principal decision 2); `Inject` only invalidates the VFS listing | D2's tee records Drive's change for the copy |
| journal | none (6.3) | |

The audit log grows by one line per conflict; no rotation planned.

### 6.9 Cases

| Case | Conflict? | Behaviour |
|---|---|---|
| New file, nothing on Drive (`Put`) | no | inner `Put` |
| New file, same name on Drive | by the "no base" rule or the transfer record | 6.4 |
| Atomic save over `P`, remote unchanged | no | plain update by `cur`'s ID |
| Atomic save over `P`, remote changed | yes when a base is known, or the remote changed after the save's content | 6.5 |
| Only local changed | no | plain update |
| Both changed | yes | 6.5.1 or 6.5.2 |
| Both changed to identical content | no | nothing uploaded |
| Remote touched only | no | plain update |
| Rename of a dirty file, remote changed | yes | snapshot base (6.3) |
| Touch of a dirty file | no remote stamp | snapshot; mtime travels with the upload |
| Remote deleted or renamed while dirty | delete-vs-modify | 6.5.3 |
| Remote replaced (new ID) | by content vs base | update goes to the new ID |
| Local edit during the upload | no | rclone cancels and re-queues |
| `.old.<N>` copy of an existing file | never | plain upload; Drive keeps the revision |
| Google Doc | no | pass-through; Drive refuses, as today |

## 7. Alternatives considered

- **A1. A homedrive Bolt journal (as #179 says).** Its own data, carries
  `remote_id`. Loses on drivers 1 and 4: no entry for dirty items at upgrade, an
  fsync per downloaded version, and renames and evictions it cannot see.
- **A2. Remote newer: return an error after saving the copy.** Loses on driver 3:
  the writeback retries forever and the item never becomes clean.
- **A3. Remote newer: relabel the copy as `P`.** Loses on driver 1: `Remove` or
  rename of `P` would act on the only copy of the local content.
- **A4. Local newer: move the remote to `.old.<N>`, then upload a new file** (#179's
  wording, NAS mode). Simple, mirrors NAS mode. Loses to copy-then-update
  (principal decision 1): the move gives `P` a new ID, so shares, links and
  revision history follow the loser, and `dst` would need rebinding to a new
  object.
- **A5. No base: always conflict, or always plain update.** Rejected in 6.4.
- **A6. Fill the transfer record from listings too (reviewer's suggestion).** More
  hits after a restart, but a listing records the newest remote, so a remote
  change seen by the VFS before the upload becomes the base and the conflict is
  missed.
- **A7. No GuardFs, steer the queue from outside.** Cannot work: rclone's upload
  still writes the local content to `P`.

## 8. Consequences

Better: the trial's loss cannot happen; a new local file no longer overwrites a
same-named Drive file silently; a dirty file whose remote was renamed no longer
writes into it by ID; touching a dirty file no longer stamps the remote with the
local time; `P` keeps its Drive ID in a local-newer conflict.

Worse: one more Drive metadata call per upload (*inferred* 0.1-0.3 s, off the
user's path); a small metadata read per upload, `Move` and `SetModTime`; the
rebased object and the rebinding are subtle and need block comments and the C5
test. Desktop mode depends on two more fields of rclone's internal
`vfscache.Info` (`Fingerprint`, `Dirty`), on top of `cacheprobe`'s three.

Harder to change: the `vfsMeta` reliance (pinned by a test); the event payloads
D5 publishes.

## 9. Cross-cutting concerns

- **Security.** No listener, no secret. Audit file 0600 in the private state dir.
  Paths logged, contents never.
- **Privacy.** Copies stay in the user's Drive next to the original; no new scope.
- **Observability.** Section 6.8; `conflicts_24h` is D5's.
- **Failure modes.** Section 6.7.
- **Rollout.** No schema, no config key, no migration; cache paths and
  fingerprints unchanged, so dirty items waiting at upgrade get the check on their
  first upload. Rollback: the previous binary uploads as before.
- **Pi 3B+ budget.** Tables: snapshots ≤ 1,024, transfers ≤ 4,096, reservations
  tiny (*inferred* under 1 MiB together). No extra disk writes except audit lines.

## 10. Impact on existing conventions

- **rclone allow-list (needs approval).** `guardObject` cannot embed `fs.Object`,
  because its identity and content must be rebound under a mutex (6.2); so it
  declares `Hash(ctx, hash.Type)` itself, and that signature needs
  `github.com/rclone/rclone/fs/hash`. `GuardFs.Hashes()` could be promoted from an
  embedded `fs.Fs`, and the hash *value* comes from `operations.CommonHash`, so
  this one method is the only reason. The package is already linked by `fs`
  (size delta 0, measured in C2). Proposal: add it to the desktop-only list in
  AGENTS.md and the `homedrive-rclone-import` skill. `lib/encoder` stays off.
- **desktop-mode.md 8.7** (store reused for a fingerprint journal) and **8.5**
  (local newer "move") disagree with this design; C5 updates both once the
  decisions are accepted.
- **Conflict skill.** C4 adds a **desktop-mode** subsection: `<N>` from one Drive
  listing plus the cache plus reservations, and the desktop test rows. The NAS
  rule "use the journal, not the filesystem listing" stays as written for NAS mode
  (minor m4).
- Conventions otherwise unaffected: slog JSON, `%w`, files under 500 lines,
  functions under 80, `TestXxx_Case`, no Google calls.
- **NAS mode** untouched: nothing changes outside `internal/desktop/`,
  `cmd/homedrive/mount*.go` and docs (plus AGENTS.md and skill text).

## 11. Tests and confirmation

Unit tests use `fakeDriveFs` (`fakedrive_test.go`, C2): an in-memory `fs.Fs` with
Drive's semantics where they matter (`Put` updates an existing name, `Update`,
`Move`, `Copy`, `SetModTime` by ID, `PutUnchecked`, `ID()`, Google Doc objects,
injectable errors, a call log).

| Skill row | Desktop test |
|---|---|
| Local newer | `TestGuard_Conflict_LocalNewer`: copy at `P.old.1`, `P` updated with the same ID, both events, audit line |
| Remote newer | `TestGuard_Conflict_RemoteNewer`: `P` unchanged, local at `P.old.1`, `dst` rebased (ID = winner, MD5 = copy) |
| Equal mtime, default | `TestGuard_Conflict_EqualMtime`: local wins, WARN |
| Equal mtime, `remote_wins` | n/a: no policy setting |
| `<N>` collision | `TestGuard_OldN_Collision`: `.old.1` on Drive or only in the cache gives `.old.2` |
| Repeat conflict on a suffixed path | `TestGuard_CopyRule`: `f.md.old.1` with `f.md` uploads, no conflict |
| Suffix-like unrelated file | `TestGuard_CopyRule_AnyPrefix`: `budget.old.2.old.1` exempt when `budget.old.2` exists; `budget.old.2` alone conflicts normally |
| Loser rename fails | `TestGuard_CopyFails`: error, Drive unchanged, ERROR, no `resolved` |
| Missing journal entry | `TestGuard_NewFile_NoRemote`: plain upload, no event |
| Both sides deleted | n/a: a local delete is a synchronous remote delete |
| Delete vs modify | `TestGuard_RemoteDeleted`, `TestGuard_RemoteRenamed` |
| (desktop) | `TestGuard_AtomicSave` (base empty: transfer record unchanged → plain; no record, remote older → plain; no record, remote newer → conflict), `TestGuard_UpdateRebindsDst` (each outcome through `verify`; `Remove` never called), `TestGuard_MoveSnapshotsBase`, `TestGuard_SetModTime_Dirty`, `TestGuard_SameContent`, `TestGuard_TouchOnly`, `TestGuard_Replaced_NewID`, `TestGuard_GoogleDoc_PassThrough`, `TestGuard_RetryReusesCopy`, `TestGuard_BaseUnknown_Retryable`, `TestGuard_Features_NoBypass` |

Integration tests (C5): real `vfs.New` over the local backend wrapped in GuardFs
(a test `fs.Fs` embeds it and adds a no-op `ChangeNotify` so the relay registers);
"remote" changes are made in the backing directory:

- the trial: write, close, change the remote, upload; both versions exist, item clean;
- **gedit pattern**: write `.goutputstream-XXXXXX`, rename over `P`, with and
  without a remote change; **rsync pattern**: `.P.XXXXXX`, rename over `P`;
- rename of a dirty file after a remote change; touch of a dirty file (no remote stamp);
- remote newer: re-read `P`, assert the winner, time it; writeback queue empty;
- restart: `VFS.Shutdown`, new `vfs.New`; reloaded dirty item still conflicts;
- cache paths and fingerprints identical with and without GuardFs.

Review questions: does any method call `inner` instead of `g.remote`? Does every
`Update` path end in `rebind`? Are `OpenWriterAt`, `OpenChunkWriter`, `PutStream`,
`PutUnchecked` absent from `Features()`? Is the arm64 size delta in the PR?

## 12. Child issues

One PR each, in order; sizes include tests (*inferred*), each under ~700 lines.

| # | Title | Depends on | Size | Files | Verified by |
|---|---|---|---|---|---|
| C1 | `cacheprobe`: expose `Fingerprint` and `Dirty` | none | ~80 | `cacheprobe/cacheprobe.go`, its tests, `cacheprobe_rclone_test.go` | pinned test: keys present; a dirty item keeps its old fingerprint after a remote change |
| C2 | `GuardFs` skeleton: pass-through, features, unwrapping, `guardObject` with `rebind`, `notifyRelay`, `fakeDriveFs`, wiring; `fs/hash` allow-list entry | allow-list approval | ~650 | `guardfs.go`, `guardobj.go`, `guardnotify.go`, `fakedrive_test.go` (+ tests), `mounter_rclone.go`, AGENTS.md, rclone-import skill | identical cache paths and fingerprints; no bypass features; unwrapping; relay; existing desktop tests unchanged |
| C3 | Base and decision, detect-only: base resolution (6.3) with snapshots in `Move`/`SetModTime` and the transfer table, copy rule, decision table, plain update / nothing-to-upload with rebinding. A detected conflict is logged (WARN) and uploaded as today. | C1, C2 | ~600 | `conflict_base.go`, `conflict_guard.go` (+ tests), `guardfs.go`, `guardobj.go` | `TestGuard_AtomicSave`, `UpdateRebindsDst`, `MoveSnapshotsBase`, `SetModTime_Dirty`, copy-rule and detection rows |
| C4 | Resolutions and events: 6.5.1-6.5.3, naming and copy reuse, `conflictEvents`, audit log, desktop subsection of the conflict skill | C3 | ~650 | `conflict_resolve.go`, `conflict_names.go`, `conflict_events.go` (+ tests), `run.go`, skill | the resolution rows of section 11 |
| C5 | Integration tests under a real VFS; desktop-mode.md 8.5/8.7 update; PLAN.md D4 tick | C4 | ~400 | `conflict_rclone_test.go`, docs | section 11 integration list; convergence time in the PR |

C1 and C2 can be reviewed in parallel. C3 alone is safe to merge: it changes no
upload outcome except that updates go to `cur`'s ID with `dst` rebound.

## 13. Decisions

Principal decisions (taken by the reviewer for the maintainer, 2026-12-05):

| Decision | Alternatives | Why | How to reverse |
|---|---|---|---|
| P1. Local newer: server-side copy of the remote to `<path>.old.<N>`, then update `<path>` by ID. Replaces #179's "move" wording; both versions still on Drive. | move then upload (A4, NAS mode) | keeps `P`'s ID, shares, links and revisions; no rebinding to a moved object | swap steps 2-3 of 6.5.1 for move + `PutUnchecked` and rebind to the new object |
| P2. No change-feed records for conflict copies in D4 | emit `item` for `P` and the copy | D2's tee records the remote change; #179 does not need it | one `feed.Emit` pair in `conflict_resolve.go` |
| P3. Base from rclone's `vfsMeta`, no store journal (**deviation** from #179 AC 1 and AC 5's "journal"), with the in-memory snapshot and transfer tables | Bolt journal (A1) | right for upgrade and restart cases, no writes | journal writer in `Open`/`Put`/`Update`, switch `conflict_base.go` |

Decisions this design takes that the maintainer may rediscuss:

| Decision | Alternatives | Why | How to reverse |
|---|---|---|---|
| GuardFs skeleton built in D4 | wait for D2 | D4 cannot work without it | none needed |
| "No base": conflict only when the remote changed after the local write | always conflict; always plain (A5) | no false conflicts on atomic saves, catches remote-after-local | change one row of 6.4 |
| Transfer table not filled by listings | fill it (A6) | listings carry the newest remote | add `List`/`NewObject` fills |
| Touch of a dirty file does not stamp the remote | let rclone stamp it | keeps `newer_wins` honest; the mtime arrives with the upload | pass `SetModTime` through |
| Remote newer returns a rebased object | error (A2), relabel (A3) | only option keeping writeback finite and IDs right | n/a |
| Delete or rename vs modify keeps the modified file at `P` | conflict copy; drop the edit | same as NAS #152 | change 6.5.3 |
| `.old` copy of an existing file: never checked | conflict with collapse | the "no chains" decision | remove 6.4 step 1 |
| Retries may emit a second `conflict.detected` | persist an in-progress record | stateless; copies are not duplicated | add the record |
| Google Docs pass through | save the edit as a copy | not a conflict | add a row to 6.4 |
| No retention of desktop copies | port PLAN.md 11.5 | rare; retention deletes user data | later issue |
| `fs/hash` on the desktop allow-list | embed `fs.Object` (cannot rebind safely) | required by `Hash`'s signature; size 0 | n/a |

## 14. Open questions and what is not established

Open for the maintainer:

1. Accept P3 (deviation from #179 AC 1 and the "journal" of AC 5)?
2. Approve `github.com/rclone/rclone/fs/hash` for desktop code?
3. Accept the "no base" mtime rule and its residual miss (6.4)?
4. Google Docs edits: leave them failing, or save them as a copy (out of scope as written)?

Settled in C5 (issue #248; `conflict_rclone_test.go`,
`conflict_rclone_more_test.go`, `conflict_rclone_cache_test.go`). Method: a real
`vfs.New` (cache mode full, rclone v1.76.0) over the local backend wrapped in
`GuardFs`; "Drive" edits are made in the backing directory. The test remote
adds what the local backend lacks and Drive has: server-side `Copy`, in-place
uploads (the local backend uploads to a `.partial` name and renames, which
bypasses `Put`/`Update`), MD5 only, and objects whose size, mtime and MD5 are
frozen when listed. No live Drive and no FUSE mount.

- **Time until the winner is served after a remote-newer resolution:** 3 to
  14 ms from the `conflict.resolved` event to the first read returning the
  winner (16 runs, with and without `-race`; always the first read). The
  control without `InjectChange` serves the local content indefinitely
  (checked for 0.5 s), so the injection is what makes it converge. A Drive
  remote adds its directory listing and the winner's download. The writeback
  queue was empty (0 queued, 0 in progress) at that point.
- **Does `Item.rename` leave the on-disk metadata stale:** yes. Right after
  `Dir.Rename` of a dirty file the metadata file at the new name still holds
  the pre-rename fingerprint; the next save (here, closing a handle) writes
  the fingerprint recomputed from the object `Move` returned, which is the
  remote edit's. The snapshot (6.3) is what keeps the base: the conflict was
  found with `base_source=snapshot`.
- **Base loss on re-open plus touch (6.3): occurs** (#287). `File.SetModTime`
  calls `Cache.SetModTime`, `Item.setModTime`, then `_updateFingerprint()`,
  which reads `item.o`; a re-open with I/O after a re-list sets `item.o` to the
  re-listed object (`_checkObject`), so the base becomes the remote's and the
  conflict is missed. `TestGuardRealVFS_AfterRelist` reproduces it for a touch
  (with a one-byte read; without I/O the open is lazy and never reaches the
  item); a write and a truncate after the re-open keep the base. Fixed in #287
  by the snapshot at the change notification (6.3); the residual cases are
  listed there.
- **Touch of a dirty file:** the remote mtime is unchanged by the touch; the
  touch time travels with the upload and decides `newer_wins`.
- **Restart:** a dirty item survives `VFS.Shutdown` and a new `vfs.New`; with
  the guard's tables empty the base comes from the item metadata and the
  conflict is found.
- **Cache layout:** `diskCache` `path` and `pathMeta`, every cache file path
  and every fingerprint are identical with and without `GuardFs`.

New finding, not a design error: an atomic save (rename over `P`) within
`--vfs-handle-caching` (default 5 s) of the last read of `P`. The old item of
`P` is still open; when it closes, `Item._actualClose` sets the mtime of the
cache file at `P` from the old remote object and saves the old item's metadata
over the renamed one's (the dirty flag reads false for a moment). The upload
then carries the old file's mtime, so `newer_wins` can pick the remote over a
fresh save. The tests wait out the handle-caching window before the rename to
test the guard rather than this rclone race. Fixed in #288 by setting
`HandleCaching = 0` in `vfsOptions`: no old item outlives its last close, so
nothing closes over a renamed file. The metadata on disk stayed `Dirty=false`
from that late close until the upload, so a crash in the window dropped the
edit (measured: `TestGuardRealVFS_AtomicSaveCrashWindow` failed before the
change). Cost, measured on x86: a cached open+read+close goes from 74 us to
370 us; the cached ranges stay in the item metadata, so nothing is
downloaded again.

Not measured: behaviour under clock skew for the "no base" rule (not in #248's
list; the rule compares the remote mtime with the cache file's mtime plus one
second, so a remote clock more than one second ahead counts as a change).
