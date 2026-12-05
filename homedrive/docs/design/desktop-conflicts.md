# Desktop mode D4: conflict handling (design, proposed)

Status: **proposed**, for review. Issue #179 (phase D4 of epic #147). Base design:
`desktop-mode.md` (sections 8.1, 8.4, 8.5, 8.7, 8.8, 11, 12). Related:
`nautilus-extension.md` (sections 6.3, 6.7, Q12, Q13), PLAN.md section 11, the
`homedrive-conflict-resolution` skill. rclone source read: v1.76.0 (the version
`homedrive/go.mod` pins). There is no `docs/architecture/ARCHITECTURE.md`; this
design was built from AGENTS.md, PLAN.md, the two desktop design documents and the
code on `campaign/153-nautilus`. A `principal-documenter` run to produce that
reference is still worth doing.

Marking used below: **verified** means read in the code (file and function
cited); *inferred* means reasoned from the code but not run; **not established**
means neither, with the test that settles it.

## 1. The ask

When the VFS uploads a dirty cached file, homedrive must notice that Drive changed
the same file since the cache copy was taken, and then apply `newer_wins` with both
versions kept on Drive as `<path>` and `<path>.old.<N>`, without ever creating
`.old.<N>` chains. Today rclone silently uploads the local version over the newer
remote one (trial of 2026-11-15, desktop-mode.md section 3.2).

## 2. What happens today (verified)

- The dirty item is uploaded by `vfs/vfscache/item.go` `Item._store`, which calls
  `operations.Copy(ctx, c.fremote, item.o, name, cacheObj)`. `fremote` is the
  `fs.Fs` given to `vfs.New`; `item.o` is the remote object the item was last
  opened with (may be nil for a new file); `cacheObj` is the local-backend object
  for the cache file.
- `fs/operations/copy.go`: with `dst != nil` and an in-place upload (Drive has no
  `PartialUploads`), `updateOrPut` calls `dst.Update`; with `dst == nil` it calls
  `f.Put`. After the call, `copy.verify` compares the size and the common hash
  (MD5 for Drive) of `src` and the returned object. **On a mismatch it calls
  `removeFailedCopy`, which deletes the returned object.** On an error it returns
  the error and the writeback retries.
- `backend/drive/drive.go` `Fs.Put`: if an object already exists at the path, it
  calls `existingObj.Update`. So a new local file whose name was created on Drive
  meanwhile also overwrites silently. Drive `Object.Update` writes **by file ID**.
- `item.go` `_checkObject`: when the remote fingerprint differs from the cached
  one and the item is dirty, rclone logs "remote object has changed but local
  object modified - keeping it" (line 925) and **keeps the old fingerprint**.
- `vfs/vfscache/writeback/writeback.go` `upload`: an error re-queues the item with
  a doubling delay capped at 5 min, **forever**. A write to a file whose upload is
  running cancels that upload (`WriteBack.Add` with `modified`) and re-queues it.
- Desktop mode today hands the raw Drive `fs.Fs` to `mountlib.NewMountPoint`
  (`internal/desktop/mounter_rclone.go` `RcloneMounter.Mount`). There is no
  `GuardFs`, and desktop mode does not use `internal/store` at all (pins persist in
  `pins.json`, `internal/desktop/pins/store.go`).

## 3. Goals and non-goals

Goals:

- G1. Before every upload, compare the remote file with the version the local edit
  started from; a conflict exists only when both changed.
- G2. `newer_wins`, both versions on Drive: local newer moves the remote to
  `<path>.old.<N>` server-side, then uploads; remote newer uploads the local
  content as `<path>.old.<N>` and the mount then shows the remote version.
- G3. No conflict chains: no conflict on a file that is itself a `.old.<N>` copy;
  `<N>` from `internal/oldsuffix.NextOldN`, free on Drive and in the cache.
- G4. The writeback never loops and never deletes data as a side effect of the
  resolution.
- G5. `conflict.detected` / `conflict.resolved` recorded now (slog, audit log,
  change feed) with NAS mode's payloads, ready for D5's MQTT publisher.
- G6. NAS mode unchanged.

Non-goals (deliberately out):

- `.old.<N>` retention and GC on Drive (PLAN.md section 11.5). Desktop conflicts
  are rare; copies accumulate until the user deletes them. A later issue.
- A configurable policy (`local_wins`/`remote_wins`) or suffix format. Desktop mode
  stays `newer_wins` and `.old.%d`, which the Nautilus extension already assumes
  (nautilus-extension.md section 6.3).
- Conflicts on directories, renames and deletes. Those operations are synchronous
  through the VFS and fail rather than queue (desktop-mode.md section 8.4).
- Fixing rclone's own handling of a dirty file whose remote was deleted (the file
  disappears from the listing until its upload lands, section 6.9).
- Google Docs: exporting, importing, or preserving edits to exported Docs.
- The bounded timeouts, `IssueTable`, `ChangeNotify` tee, `Remove` records and
  `drive.reachable` of D2 (#177).

## 4. Quality drivers

1. **No silent loss.** When a dirty file uploads after Drive changed it, both
   contents exist on Drive after the upload succeeds; when anything fails part
   way, the next retry finishes the job without losing either side.
2. **Writeback stays finite.** After a resolution the item is clean within the
   same upload attempt; no item is retried more than rclone already would for a
   network error.
3. **Pi-class budget** (AGENTS.md "Target hardware"). No per-file persistent state,
   no extra disk write per download; per upload at most one extra Drive metadata
   call and one read of a file of at most 64 KiB.
4. **Testable without Google.** Every case runs against a fake `fs.Fs` or the local
   backend under a real VFS.

## 5. Fit, and the D2 dependency

**Fit: an architectural increment is needed, and it is the one desktop-mode.md
section 8.1 already planned: `desktop.GuardFs` between the VFS and the Drive
`fs.Fs`.** Nothing else sees the upload: rclone exposes no pre-upload hook, the
writeback queue cannot be steered from outside except by delaying it, and the
upload always goes to `fremote`. Without a wrapper D4 cannot be built.

**D2 conclusion.** D4 needs only the GuardFs *skeleton*: a pass-through `fs.Fs`
and `fs.Object` wrapper, the `ChangeNotify` relay, and the upload interception.
None of D2's own scope is needed. So D4 builds the skeleton (child C2, section 12)
and D2 later adds its concerns on top; phases are not reordered, only the
skeleton moves from D2's PR to D4's. To keep the two from colliding:

| D4 builds (owns) | D2 adds later, without changing D4's code paths |
|---|---|
| `GuardFs` / `guardObject` types, constructor, wiring in `RcloneMounter.Mount` | a deadline per remote call: D2 replaces the field `g.remote` (the backend `fs.Fs` every GuardFs method calls) with a deadline-bounded decorator, so D4's extra calls (`NewObject`, `Move`, `PutUnchecked`) inherit it |
| full pass-through of features, object wrapping in `List`/`ListR`/`NewObject` | `EIO` mapping of timeouts |
| `notifyRelay`: stores the VFS callback, `Inject(path, type)` | the tee to the change feed inside `notifyRelay` |
| `Put` / `guardObject.Update` bodies (the conflict guard) | `IssueTable`: records the error returned by `Put`/`Update`/`Open` in a wrapper around those bodies |
| | `Remove`/`Rmdir` records, `drive.reachable` |

D2's upload deadline must be long enough for large files; a deadline that fires
between the move and the upload of a local-newer resolution is handled by the
in-progress record (section 6.7).

## 6. Proposed design

### 6.1 Components

All new code lives in `homedrive/internal/desktop` (rclone VFS imports allowed
there).

| File (new unless noted) | Content |
|---|---|
| `guardfs.go` | `GuardFs`: `fs.Fs` pass-through, features, `Move`/`Copy`/`DirMove` unwrapping |
| `guardobj.go` | `guardObject`: `fs.Object` pass-through, `ID()`, `MimeType()`; the "rebased" variant of 6.5.2 |
| `guardnotify.go` | `notifyRelay` |
| `conflict_base.go` | the base fingerprint (6.3) |
| `conflict_guard.go` | decision table (6.4) |
| `conflict_resolve.go` | the two resolutions and delete-vs-modify (6.5) |
| `conflict_names.go` | `.old.<N>` choice (6.6) |
| `conflict_events.go` | events, audit, feed (6.8) |
| `cacheprobe/cacheprobe.go` (changed) | `Info` gains `Fingerprint string` and `Dirty bool` |
| `mounter_rclone.go` (changed) | wrap the opened `fs.Fs`; after `mp.Mount()`, hand `pathMeta` to the guard |
| `run.go` / `feed_wiring.go` (changed) | hand the feed to the guard once the control server is up |

Shared packages are used, not changed: `internal/oldsuffix` (as is) and
`store.Auditor` (a JSONL writer over an `io.Writer`, no Bolt).

### 6.2 GuardFs skeleton

- `NewGuardFs(inner fs.Fs, opt GuardOptions) *GuardFs`. `Name()`, `Root()`,
  `String()`, `Precision()`, `Hashes()` forward to `inner`. This keeps
  `fs.ConfigString` and therefore the VFS cache directory
  (`vfscache.New`: `vfs/<Name>/<Root>`, `vfsMeta/<Name>/<Root>`) **identical to
  today**, so caches and dirty items written before the upgrade stay valid. It
  also keeps `fs.Fingerprint` strings identical (they use the Fs's precision,
  hashes and `SlowHash`/`SlowModTime` flags), so no clean item is dropped as stale
  at upgrade. A test pins both.
- Features: rclone's wrapper idiom, `(&fs.Features{<all booleans true>}).Fill(ctx,
  g).Mask(ctx, inner).WrapsFs(g, inner)`. GuardFs implements `Mover`, `DirMover`,
  `Copier`, `Purger`, `ChangeNotifier`, `DirCacheFlusher`, `Abouter`, `ListRer`,
  `Shutdowner`, `CleanUpper`, so the VFS keeps every feature the Drive backend has.
  It deliberately does **not** implement `PutStreamer`, `PutUncheckeder`,
  `OpenWriterAter` or `OpenChunkWriter`: each would let an upload bypass `Put`/
  `Update` (`operations.Copy` prefers multi-thread copy when the destination has
  `OpenWriterAt`/`OpenChunkWriter`). Drive has neither of the last two today; the
  test asserts they stay nil.
- Objects returned by `List`, `ListR`, `NewObject`, `Put`, `Move`, `Copy` are
  wrapped in `guardObject` (`Fs()` returns the GuardFs). `guardObject` implements
  `fs.IDer` and `fs.MimeTyper` (forwarded) and **not** `fs.ObjectUnWrapper`
  (nothing in the VFS path needs it, and it would offer a way around `Update`).
- `Move`, `Copy`: Drive's `Fs.Move`/`Fs.Copy` type-assert the source to its own
  object types (`drive.go:3087`, `2842`) and return `ErrorCantMove`/`ErrorCantCopy`
  otherwise, so GuardFs passes the unwrapped inner object and wraps the result.
  `DirMove` likewise passes `inner` when the source Fs is a GuardFs (`drive.go:3205`).
- `notifyRelay`: `GuardFs.ChangeNotify(ctx, fn, pollCh)` stores `fn` (atomic) and
  calls `inner`'s `ChangeNotify(ctx, relay, pollCh)`, where `relay` calls `fn`.
  `Inject(path, fs.EntryObject)` calls the stored `fn`; before `vfs.New` registered
  it, `Inject` is a no-op. The VFS callback (`vfs/dir.go` `Dir.changeNotify`)
  invalidates the parent directory's listing (verified).

### 6.3 Where the "journal" lives: rclone's own item metadata (deviation)

The base of a local edit is the remote version the cached content was taken from.
Three options were compared:

| | (a) homedrive journal (Bolt, `internal/store`) written on each download | (b) rclone's per-item `Fingerprint` in `vfsMeta` | (c) the `dst` object rclone passes to `Update` |
|---|---|---|---|
| Correct base after a re-open of a dirty file once the VFS saw the new remote | yes | **yes**: `_checkObject` keeps the old fingerprint for dirty items (item.go:919-926) | **no**: `item.o` becomes the new remote object, the conflict is missed |
| After a restart (dirty items re-queued by `Item.reload`, which opens them with a fresh `NewObject`) | yes | **yes** | **no**, same reason; this is the trial's scenario |
| Dirty items cached before D4 was installed | **no entry**: no baseline | **yes** | partly |
| Extra writes | one Bolt TX (fsync) per newly downloaded version; the pinner's warm-up of a 10k-file folder is 10k TXs | **none** | none |
| State to keep coherent | renames, directory renames, evictions: GuardFs must rewrite or prune the journal | none: rclone renames and removes the metadata with the item | none |
| Format risk | none | internal rclone JSON (`vfscache.Info`, no json tags); already read by `cacheprobe` and pinned by `cacheprobe_rclone_test.go` | none |
| Carries `remote_id` | yes | no | yes |

**Decision: (b), with (c) as the fallback.** GuardFs reads the item's metadata at
upload time through `cacheprobe` (extended with `Fingerprint` and `Dirty`;
`pathMeta` from `VFS.Stats()["diskCache"]["pathMeta"]`, as `cacheprobe` already
does). If the file is torn (rclone rewrites it in place, `Item._save`), the read is
retried 3 times 10 ms apart. If it is still unreadable, or the name is one
`cacheprobe.encodesAsIs` refuses, the base is the fingerprint of the `dst` object,
and a WARN is logged with the path. If `pathMeta` is not yet known (an upload in
the first milliseconds after `vfs.New`), `Update`/`Put` return a retryable error
and the writeback tries again after its delay.

**This deviates from #179's first acceptance criterion** ("on download the store
journal records the remote fingerprint `(path, remote_id, remote_mtime,
remote_md5)`") and from desktop-mode.md section 8.7 (`internal/store` reused for a
fingerprint journal). rclone already records the same thing, at the right moments,
in a file it keeps consistent itself. `remote_id` is not needed: GuardFs always
compares with the object currently at the path, fetched fresh (6.4), so a replaced
file (new ID) is caught by content, and the upload never goes to a stale ID. **This
needs the maintainer's agreement.** Reversal: add a journal writer in
`guardObject.Open`/`Put`/`Update` and switch `conflict_base.go` to it; nothing else
changes.

Comparing a base with the current remote. The fingerprint is
`size[,modtime][,hash]` (`fs/fingerprint.go` `Fingerprint`); for Drive the hash is
MD5 (`hash.Set.GetOne`, MD5 is the lowest type). GuardFs computes
`fs.Fingerprint(ctx, cur, fastFingerprint)` with the VFS's `FastFingerprint`
option. Equal strings: unchanged. Different strings: when both carry a 32-hex MD5
as last field, the remote changed only if the MD5s differ (a touch-only remote
change is not a content change, as in NAS mode's `remoteChangedSince`); otherwise
changed.

Known weaknesses of (b) (*inferred*): `Item.setModTime` and `Item.rename`
recompute the fingerprint from `item.o` (item.go:1344-1347, 1577). If a dirty file
is re-opened after the VFS saw the new remote and then touched or renamed, the base
moves to the new remote and that conflict is missed. This needs four events in
one write-back window; the integration test in C5 records it as a known case.

### 6.4 The upload decision

`GuardFs.Put(ctx, in, src)` and `guardObject.Update(ctx, in, src)` both call
`g.upload(ctx, dst, in, src)` (`dst` nil for `Put`). Steps, with `P = src.Remote()`:

1. **Copy rule.** If `IsOld(P)` and its base (`Matcher.Base`) exists on Drive or in
   the cache: no conflict check. Upload as rclone would (`cur.Update`, or
   `PutUnchecked` when nothing is at `P`). Log INFO "conflict check skipped,
   .old copy".
2. `cur := g.remote.NewObject(ctx, P)` (one Drive call). Other errors than
   not-found: return them (the writeback retries).
3. `base` per 6.3 (`""` when the file was created locally).
4. Decide:

| `base` | `cur` | Result |
|---|---|---|
| none | not found | plain new file: `PutUnchecked` |
| none | found, same MD5 as `src` | nothing to upload: return `cur` |
| none | found, different | **conflict** (both created the name) |
| set | not found | **delete-vs-modify**: keep modified (6.5.3) |
| set | found, unchanged vs base | plain update: `cur.Update` (not `dst.Update`: `cur` is the file at `P` now) |
| set | found, changed, same MD5 as `src` | nothing to upload: return `cur` |
| set | found, changed, different | **conflict** |
| any | found, Google Doc (MIME `application/vnd.google-apps.*`, size -1, no MD5) | pass through to `cur.Update`, which the backend refuses (`drive.go:4599`); not a conflict |

`src`'s MD5 is only computed when the remote changed and the sizes are equal (the
local backend reads the cache file once).

5. On a conflict, the winner is `newer_wins` on `src.ModTime` (the cache file's
   mtime: the last write, `Item._dirty`, or the user's `Chtimes`) against
   `cur.ModTime`, both truncated to the backend precision. Equal: local wins, WARN,
   as NAS mode does.

### 6.5 Resolutions

#### 6.5.1 Local newer

1. `oldPath` per 6.6; emit `conflict.detected`.
2. Server-side move: `g.remote.Features().Move(ctx, curInner, oldPath)`. Drive
   renames by ID (keeps ID, revisions, shares on the loser). If `Move` is nil or
   fails: ERROR log, audit error line, return the error. Nothing has changed; the
   item stays dirty and retries.
3. Upload: `PutUnchecked(in, src)` creates a new file at `P` (the path is free).
4. `dst` (when not nil) now forwards to the new object, so `copy.verify` compares
   `src` with the uploaded file and passes; `Put` returns the wrapped new object.
5. `notifyRelay.Inject(oldPath)`, feed records for `P` and `oldPath`,
   `conflict.resolved`, audit line.

The VFS directory cache shows `.old.<N>` after the parent directory is re-read:
the injection invalidates it at once, and Drive's own change for the moved file
invalidates it again within one poll interval (`Dir.changeNotify`).

#### 6.5.2 Remote newer

1. `oldPath` per 6.6; emit `conflict.detected`.
2. Upload the local content to `oldPath`: `PutUnchecked(in, fs.NewOverrideRemote(src,
   oldPath))`. `PutUnchecked` (not `Put`) never updates a file that appeared at
   `oldPath` meanwhile; at worst Drive holds two files of that name.
3. The writeback must see success, or it retries forever (section 2), and
   `copy.verify` must pass, or rclone deletes the returned object. So GuardFs
   returns a **rebased** object: identity of the winner, content of the copy.

| `rebased` method | Answers from |
|---|---|
| `ID`, `Remove`, `SetModTime`, `Update`, source of `Move`/`Copy` | `cur` (the winner at `P`) |
| `Size`, `Hash`, `ModTime`, `Open` | the new `oldPath` object (the local content) |

   `verify` passes (size and MD5 are the local content's). rclone then sets
   `item.o` to it and recomputes the item's fingerprint from it
   (`Item._store`, `_updateFingerprint`): the fingerprint now describes exactly
   what the cache file holds, and the item is clean. A cache reset (ENOSPC) that
   re-downloads reads the copy, which matches. A rename in that window goes through
   `GuardFs.Move` and returns a rebased object again, so the cache never claims the
   winner's content.
4. `Inject(P)`: the parent directory is re-listed on its next access;
   `_readDirFromEntries` calls `File.setObjectNoUpdate` with the fresh winner
   object (`vfs/dir.go:749`); the next open runs `_checkObject`, sees a different
   fingerprint on a clean item, removes it ("stale (remote is different)") and
   downloads the winner. If a listing slips in between the injection and rclone's
   `storeFn` (`File.setObject`), Drive's change for the new `oldPath` file in the
   same directory invalidates it again within one poll interval.
5. Feed records for `P` and `oldPath`, `conflict.resolved`, audit line.

An application that still has `P` open keeps reading the local content until it
re-opens the file. Until the directory is re-read, a new open also serves the
local content. **Not established:** the time from resolution to the winner being
served. C5 measures it under a real VFS (expected: the next access after the
injection, at most one poll interval).

If the user writes `P` again before the re-list, the next upload is a new conflict
(base = the local content, remote = the winner): newer wins again, and nothing is
lost.

#### 6.5.3 Remote deleted or renamed while the local copy was dirty

From `P`'s point of view both are "not found". Resolution as NAS mode's #152
(`syncer/conflict_delete.go`): keep the modified copy, upload it with
`PutUnchecked` as a new file at `P`, emit `conflict.detected` with resolution
`delete_vs_modify:keep_modified`, an audit `conflict` line, no `.old.<N>` and no
`conflict.resolved`. A renamed file keeps its old content under its new name; the
deleted one stays in the Drive trash. Without the guard, Drive's update by ID
would have written the local content into the renamed or trashed file.

### 6.6 Naming `.old.<N>` without chains

- `oldsuffix.New(oldsuffix.DefaultFormat)` and `oldsuffix.NextOldN(m, P, taken)`.
  Because step 1 of 6.4 already excluded copies whose base exists, `NextOldN`
  only ever sees a plain path or a suffix-like name with no base (a user's
  `budget.old.2`), which it treats literally. The collapse of #66/#65 therefore
  applies by construction and never fires.
- `taken(name)` is true when the name is (1) in a single `g.remote.List(parent)`
  done once per conflict (names kept only if they start with the base leaf plus
  `m.Pre()`), (2) present in the cache (`cacheprobe.Lookup(name).State != None`,
  which covers a dirty local file not uploaded yet), or (3) reserved by another
  resolution in this process (a small mutex-guarded set, released when the
  resolution ends). This is #151's "free on both sides" for desktop mode.

### 6.7 Retries and the in-progress record

A resolution has two remote steps. If the second fails (network, a write that
cancels the upload, a D2 deadline), the writeback retries. To make the retry
finish the same resolution instead of detecting a new conflict, GuardFs keeps an
in-memory map `P -> {kind, oldPath, winnerID}`, at most 256 entries (oldest
dropped), removed when the resolution completes:

- local newer, move done, upload failed: the retry finds `P` not found and the
  record says "moved to `oldPath`": it uploads, emits only `conflict.resolved`.
- remote newer, copy upload failed: the retry recomputes, and reuses `oldPath`
  unless that name was taken meanwhile.

After a process restart the record is gone: the local-newer half-state is then
seen as delete-vs-modify (an extra `conflict.detected`, no loss).

### 6.8 Events and records

| Record | Now (D4) | Later |
|---|---|---|
| slog | INFO per conflict (`op=conflict`, `path`, `local_mtime`, `remote_mtime`, `winner`, `old_path`); WARN equal mtime and base fallback; ERROR failed move or upload | |
| audit | `<state_dir>/audit.jsonl` (0600, append) through `store.Auditor`: `{"op":"conflict","path","resolution","old_path"}`, errors via `LogError` | |
| events | `conflictEvents` interface with the same method set as `syncer.Publisher` (`PublishJSON`, `Topic`); topics `events/conflict.detected`, `events/conflict.resolved`, payloads identical to `syncer/conflict.go` and PLAN.md section 9.2. D4 wires a nil publisher. | D5 passes the desktop MQTT publisher (`desktop/` base) |
| change feed | `feed.Emit(P, KindItem)` and `feed.Emit(oldPath, KindItem)` | the Nautilus extension shows the copy at once (nautilus-extension.md section 6.9, "+ D4") |
| journal | none (6.3) | |

The feed is created after the mount; GuardFs takes it through a setter that `Run`
calls after `installFeed`. Events before that only miss the feed record; the
extension resyncs on connect anyway. The audit log grows by one line per conflict,
so no rotation is planned.

### 6.9 The cases of the brief, classified

| Case | Conflict? | Behaviour |
|---|---|---|
| New file, nothing on Drive (`Put`) | no | `PutUnchecked` |
| New file, same name created on Drive | yes, unless same MD5 | 6.5.1 or 6.5.2 |
| Existing file, only local changed (`Update`) | no | `cur.Update` |
| Both changed | yes | 6.5.1 or 6.5.2 |
| Both changed to identical content | no | return `cur`, no upload |
| Remote touched only (mtime, same MD5) | no | plain update |
| Remote deleted while dirty | yes, delete-vs-modify | 6.5.3 |
| Remote renamed while dirty | yes, as deleted at `P` | 6.5.3 |
| Remote replaced (deleted and recreated, new ID) | by content vs base | update goes to the new ID, never the old one |
| Local edit during the upload | no | rclone cancels and re-queues; 6.7 covers a half-done resolution |
| `.old.<N>` copy with an existing base | never | plain upload (local wins; Drive keeps the revision) |
| Google Doc | no | pass-through; the backend refuses the upload, as today |

rclone behaviour left as is (verified, `vfs/dir.go` `manageVirtuals.end`): a dirty
existing file whose remote disappeared from a listing is removed from the
directory view until its upload lands and `File.setObject` adds it back.

## 7. Alternatives considered

- **A1. A homedrive Bolt journal, as the acceptance criteria say** (6.3 (a)).
  Strongest form: it is homedrive's own data, independent of rclone internals, and
  it carries `remote_id`. It loses on the drivers: it has no baseline for the dirty
  items that exist at upgrade (the trial's case), adds an fsync per downloaded
  version against driver 3, and must follow renames and evictions it cannot see
  directly. rclone's fingerprint is right in the cases that matter and costs
  nothing.
- **A2. Remote newer: return an error after saving the copy.** It never lies to
  rclone about the object. It loses on driver 2: the writeback retries forever
  (`writeback.go:365-380`), the item stays dirty, the mount serves the local content
  under `P` forever, and each retry saves another copy.
- **A3. Remote newer: return the copy object relabelled as `P`.** `verify` passes and
  no wrapper logic is needed. It loses on driver 1: `ID`, `Remove` and `Move` of
  the file at `P` would act on the copy, so deleting `P` before the re-list would
  delete the only copy of the local version.
- **A4. Local newer: server-side copy the remote to `.old.<N>`, then update `P` in
  place by ID.** It keeps `P`'s Drive ID, so shares, links and comments stay on the
  winner, and the loser also stays in `P`'s revision history. It is not chosen only
  because #179 says "server-side move" and NAS mode moves; it is listed in
  section 13 for the maintainer.
- **A5. No GuardFs: delay uploads (`vfs/queue-set-expiry`) and resolve from
  outside.** It would not touch the `fs.Fs`. It cannot work: whatever homedrive
  does first, rclone's upload still writes the local content to `P`.

## 8. Consequences

Better: the trial's data loss cannot happen; a new local file can no longer
overwrite a same-named Drive file through Drive's `Put`; a dirty file whose remote
was renamed no longer writes into the renamed file by ID; every conflict is
audited and reaches Nautilus at once.

Worse: every upload costs one more Drive metadata call (about 0.1-0.3 s *inferred*,
off the user's path since uploads are asynchronous) and one read of a small file.
The rebased object is subtle code that only makes sense with section 6.5.2's
reasoning; it needs a block comment and the C5 test. Desktop mode now depends on
two fields of rclone's internal `vfscache.Info` (`Fingerprint`, `Dirty`), on top of
the three `cacheprobe` reads.

Harder to change later: the reliance on the `vfsMeta` format (pinned by a test, so
an rclone bump that changes it fails CI); the event payloads, which D5 publishes.
A switch to A4 later changes where shares end up, which users may notice.

## 9. Cross-cutting concerns

- **Security.** No new listener, no new secret. The audit file is 0600 in the
  private state dir. Paths are logged; contents never (AGENTS.md).
- **Privacy.** Conflict copies are created only in the user's own Drive, next to
  the original; nothing leaves the account. No new Google scope.
- **Observability.** Section 6.8. `conflicts_24h` (desktop-mode.md section 8.6) is
  D5's, fed from the same events.
- **Failure modes.** Base unknown: retryable error. Move or upload fails: error, the
  item stays dirty, nothing overwritten. Half-done resolution: 6.7. Process killed
  mid-resolution: at worst an extra delete-vs-modify event. Meta unreadable: the
  `dst` fallback, WARN.
- **Rollout and migration.** No schema, no config key, no migration. The cache
  directory name and fingerprints are unchanged, so existing caches and dirty items
  carry over, and dirty items waiting at upgrade get the conflict check on their
  first upload. Rollback: the previous binary uploads as before.
- **Performance on a Pi 3B+.** No resident tables beyond the 256-entry record map
  and the reservation set; no extra disk writes except audit lines on conflicts.

## 10. Impact on existing conventions

- **rclone allow-list (needs approval).** `guardObject.Hash(ctx, hash.Type)` and
  `GuardFs.Hashes() hash.Set` cannot be written without importing
  `github.com/rclone/rclone/fs/hash`, which is not on the list. It is already
  linked (by `fs`), so the binary does not grow. Proposal: add it to the
  desktop-only list in AGENTS.md and the `homedrive-rclone-import` skill, measured
  size delta 0 recorded in the C2 PR. `lib/encoder` stays off the list (the
  `cacheprobe` rule for names that may encode differently is reused).
- **desktop-mode.md section 8.7** says `internal/store` is reused for a fingerprint
  journal; this design uses only `store.Auditor`. Section 8.5 is updated with this
  document; section 8.7 is left for the C3 PR to update if the deviation is
  accepted.
- **Conflict skill.** Its rule "use the journal, not the filesystem listing" for
  `<N>` does not hold in desktop mode, which has no journal: names come from one
  Drive listing plus the cache plus reservations (as NAS mode's #151 fix also
  consults both sides). Its mandatory-test table gets a desktop column in C3.
- Code conventions are unaffected: slog JSON, `%w`, files under 500 lines (the
  split of 6.1 keeps each file under about 250), functions under 80 lines,
  table-driven `TestXxx_Case` tests, no Google calls.
- **NAS mode** is untouched: no file outside `internal/desktop/`,
  `cmd/homedrive/mount*.go` and docs changes (AGENTS.md and the skill text aside).

## 11. Tests and confirmation

Unit tests (C3) run `g.upload` against `fakeDriveFs` (`fakedrive_test.go`): an
in-memory `fs.Fs` with Drive's semantics where they matter (`Put` updates an
existing name, `Update` and `Move` act by ID, `PutUnchecked`, `ID()`, Google Doc
objects with size -1 and no MD5, injectable errors per method). Desktop mirror of
the skill's mandatory table and PLAN.md section 16.3 "every case in 11.2":

| Skill row | Desktop test |
|---|---|
| Local newer | `TestGuard_Conflict_LocalNewer`: remote at `P.old.1` (same ID), local at `P`, both events, audit line |
| Remote newer | `TestGuard_Conflict_RemoteNewer`: `P` unchanged on Drive, local at `P.old.1`, returned object passes a `verify`-equivalent check, ID = winner |
| Equal mtime, default | `TestGuard_Conflict_EqualMtime`: local wins, WARN |
| Equal mtime, `remote_wins` | not applicable: no policy key (non-goal) |
| `<N>` collision | `TestGuard_OldN_Collision`: `.old.1` on Drive gives `.old.2`; `.old.1` only in the cache gives `.old.2` |
| Repeat conflict on a suffixed path | `TestGuard_CopyRule`: `f.md.old.1` with `f.md` present uploads, no conflict, no new copy |
| Suffix-like unrelated file | `TestGuard_CopyRule_NoBase`: `budget.old.2` without `budget` conflicts normally, loser `budget.old.2.old.1` |
| Loser rename fails | `TestGuard_MoveFails`: error returned, Drive unchanged, ERROR log, no `resolved` |
| Missing journal entry | `TestGuard_NewFile_NoRemote`: plain upload, no event |
| Both sides deleted | not applicable: a local delete is a synchronous remote delete, no upload exists |
| Delete vs modify | `TestGuard_RemoteDeleted`, `TestGuard_RemoteRenamed`: new file at `P`, renamed file untouched, `delete_vs_modify:keep_modified` |
| (desktop only) | `TestGuard_SameContent`, `TestGuard_TouchOnly`, `TestGuard_Replaced_NewID`, `TestGuard_GoogleDoc_PassThrough`, `TestGuard_HalfDone_Retry` (cancel between move and upload; retry emits no second `detected`), `TestGuard_BaseUnknown_Retryable`, `TestGuard_Features_NoBypass` |

Integration tests (C5), real `vfs.New` over the local backend wrapped in GuardFs
(a test `fs.Fs` embedding it adds a no-op `ChangeNotify` so the relay is
registered), files changed in the "remote" directory behind the VFS:

- the trial scenario: open, write, close with a long write-back; change the remote
  file; let the upload run; assert both versions exist and the item is clean;
- remote newer: after the upload, re-read `P` through the VFS and assert the
  winner's content (measures the convergence time of 6.5.2), and that the
  writeback queue is empty (no loop);
- a dirty item reloaded after `VFS.Shutdown` and a new `vfs.New` still gets the old
  base (the restart case);
- GuardFs leaves `pathMeta` and fingerprints identical to an unwrapped VFS.

Review questions: does any GuardFs method call `inner` directly instead of
`g.remote`? Does `Features()` expose `OpenWriterAt`, `OpenChunkWriter`,
`PutStream` or `PutUnchecked`? Is the CI grep still clean, and is the arm64 size
delta in the PR?

## 12. Decomposition into child issues

Each child is one PR, ordered; sizes include tests (*inferred*).

| # | Title | Depends on | Size | Files | Verified by |
|---|---|---|---|---|---|
| C1 | `cacheprobe`: expose `Fingerprint` and `Dirty` | none | ~80 | `cacheprobe/cacheprobe.go`, `cacheprobe_test.go`, `cacheprobe_rclone_test.go` | the version-pinned test asserts both keys in real rclone metadata, and a dirty item's fingerprint stays the old one after the remote changed |
| C2 | `GuardFs` skeleton: pass-through `fs.Fs`/`fs.Object`, feature mask, `Move`/`Copy`/`DirMove` unwrapping, `notifyRelay`, wiring in `RcloneMounter.Mount`; allow-list entry `fs/hash` | approval of the allow-list entry | ~450 | `guardfs.go`, `guardobj.go`, `guardnotify.go` (+ tests), `mounter_rclone.go`, AGENTS.md, rclone-import skill | existing desktop tests unchanged; new tests: identical cache paths and fingerprints, no bypass features, Move unwraps, relay forwards and injects; no behaviour change |
| C3 | Conflict guard: base, decision, resolutions, names, in-progress record, `fakeDriveFs` | C1, C2 | ~800 | `conflict_base.go`, `conflict_guard.go`, `conflict_resolve.go`, `conflict_names.go` (+ tests), `fakedrive_test.go`, conflict skill table | the unit table of section 11 |
| C4 | Conflict events: audit log, `conflictEvents`, feed records, wiring in `Run` | C3 | ~200 | `conflict_events.go` (+ test), `run.go`, `feed_wiring.go` | payload keys equal PLAN.md section 9.2; audit line shape; feed records for both paths |
| C5 | Integration tests under a real VFS, desktop-mode.md 8.7 update, PLAN.md D4 tick | C3, C4 | ~300 | `conflict_rclone_test.go`, docs | section 11 integration list; convergence time recorded in the PR |

C1 and C2 can be reviewed in parallel. If the maintainer prefers fewer PRs, C4 folds
into C3 (about 1,000 lines together).

## 13. Decisions the maintainer may want to rediscuss

| Decision | Alternatives | Why this one | How to reverse |
|---|---|---|---|
| Base from rclone's `vfsMeta` fingerprint, no Bolt journal (**deviation** from #179 AC 1 and AC 5's "journal") | Bolt journal (A1) | right for upgrade and restart cases, no writes, no coherence work | journal writer in `Open`/`Put`/`Update`, switch `conflict_base.go` |
| GuardFs skeleton built in D4, not D2 | wait for D2 (reorders phases) | D4 cannot work without it; D2's scope is untouched | none needed; D2 builds on it |
| Local newer moves the loser (as #179 and NAS mode) | copy loser, update `P` by ID (A4) | follows the AC | swap step 2-3 of 6.5.1; same events |
| Remote newer returns a rebased object | error (A2), relabelled copy (A3) | only option that keeps the writeback finite and IDs right | n/a |
| Remote deleted or renamed: keep modified at `P` | conflict copy, or drop the edit | same as NAS #152 | change 6.5.3 only |
| `.old` copy with a base: never checked, local overwrites | normal conflict with collapse | the 2026-11-15 "no chains" decision | remove step 1 of 6.4 |
| Google Docs pass through (upload fails forever, as today) | save the edit as `<name>.old.<N>` and mark the item clean | not a conflict; keeps scope | add a row to 6.4 |
| No retention of desktop `.old.<N>` | port PLAN.md 11.5 | rare, and retention deletes user data | later issue |
| `fs/hash` added to the desktop allow-list | none that compiles | required by the `fs.Object` interface; size 0 | n/a |
| Audit log at `<state_dir>/audit.jsonl`, no rotation | logrotate, size cap | one line per conflict | add a cap in C4 |

## 14. Open questions

1. Accept the `vfsMeta` base (section 6.3) instead of a store journal? (deviation)
2. Local newer: move (AC, NAS parity) or copy + update by ID (keeps shares and links
   on `P`)? This design follows the AC.
3. Approve `github.com/rclone/rclone/fs/hash` for desktop code?
4. Google Docs edits: leave them failing (today) or save them as a copy? Out of
   D4's scope as written.

Not established, settled by tests in C5: the time until the winner is served after
a remote-newer resolution; the fingerprint loss after touch or rename of a re-opened
dirty file (6.3).
