# Design: one local tree, several storage providers

- **Status**: Proposed, not approved. **Date**: 2026-12-25.
- **Supersedes**: the process-per-backend model of the Dropbox design (issue #134, unmerged docs PR #137,
  `docs/design/dropbox-backend.md` on branch `docs/dropbox-design`). Its research note stays the reference
  for Dropbox facts; section 13 says what is reused and what is dropped.
- **Reference caveat**: the repo has no `docs/architecture/ARCHITECTURE.md`, and
  `homedrive/docs/architecture.md` is stale in several places (section 15). This design works from
  `homedrive/PLAN.md` and from the code on `main` at `9f5ec51`. A `principal-documenter` refresh should
  come before or with phase M1.
- **Evidence labels**: **[code]** is verified by reading the code at `9f5ec51`. **[inferred]** is my
  reasoning; each one says what it rests on. **[#137]** is taken from the Dropbox research or design and was
  not re-checked here.

## 1. The ask

Keep one local HomeDrive tree and synchronize it with several storage providers at once. The default
provider (Google Drive today) holds the whole tree. Other providers (Dropbox first) are designated for
chosen folders, so that critical folders such as `Brain`, `KeePass` and `Home/Documents/Papiers` exist on
two or more providers.

## 2. Context: what the system is today [code]

NAS mode (`homedrive run`) is one process with one sync engine:

- `cmd/homedrive/agent.go:newAgent` builds **one** `store.Journal` (Bolt file, bucket `journal`, meta key
  `page_token`), **one** `rcloneclient.RcloneFS` for `cfg.Remote`, one watcher, one push `syncer.Syncer`,
  one `syncer.Puller` (Drive Changes API, every 30 s) and one `syncer.Bisync` (hourly full diff). They share
  one `bisyncMu` (`sync.RWMutex`): push and pull take the read lock, bisync takes the write lock.
- The watcher drops an event when the file's mtime matches the journal's `local_mtime` within 1 s
  (`watcherStoreAdapter.GetSyncRecord`, `watcher.isSelfInduced`). That is the whole loop prevention for
  writes (PLAN.md section 7.3).
- Local deletions made by homedrive go through the trash (`trash.Trasher`) wrapped by `syncer.DeleteGuard`,
  which suppresses the watcher's echo of directory removals. File moves into the trash reach the push side
  as unpaired renames and are dropped.
- Conflicts are `newer_wins`, with the loser kept as `<path>.old.<N>` on the loser's side. `N` is the
  smallest free number in the journal (`store.Journal.NextOldN`).
- The bisync mass-deletion guard (`bisync_guard.go`, #156) holds a pass's deletions when there are too
  many, or when one side looks empty.
- The rclone config path is process-global: `newRcloneFS` calls `config.SetConfigPath`. One process can
  use only one `rclone.conf`, which `internal/tokenlock` locks for the process lifetime.
- `RcloneFS` refuses anything but a `*drive.Fs` (`rclonefs.go`, the defensive cast after `buildFs`).
- `RemoteFS` (11 methods: `CopyFile`, `DeleteFile`, `RemoveEmptyDir`, `MoveFile`, `MoveDir`, `Stat`,
  `List` recursive, `ListChanges`, `GetStartPageToken`, `DownloadFile`, `Quota`) is the only seam the
  engine uses. `MemFS`, `FlakyFS` and `DryRunFS` implement it.
- Desktop mode (`homedrive mount`) has no local tree and no journal. It mounts Drive through rclone VFS,
  wrapped by `desktop.GuardFs`.

## 3. Goals and non-goals

**Goals**

1. One local tree is synchronized two-way with N providers. One provider is the **default** and covers the
   whole tree. Each other provider (**replica**) covers a list of folders. A path may be covered by any
   number of providers.
2. A change made on any provider (or locally) reaches every other provider that covers the path, through
   the local disk, and the system then goes quiet: no further transfers.
3. A provider that is down, out of quota or whose token is revoked never delays or blocks the others.
4. A deletion, a mass deletion or the loss of a whole folder on one provider cannot remove the copies on
   the other providers without passing a guard. That is the point of redundancy.
5. An existing single-provider install upgrades with no config edit, no journal rewrite and no change in
   Drive behaviour.
6. Dropbox is the first replica backend, with its own hash, case rules and name rules.

**Non-goals** (each would be nice; each is left out on purpose)

- **Replica folders in desktop mode.** Desktop mode keeps mounting the default Drive remote only (section
  6.13).
- **A Dropbox change feed (cursor, long-poll) in the first delivery.** Replicas are polled by listing their
  folders (section 6.6). The Dropbox cursor feed of #137 section 6.4 is an optional later phase (M7), and is
  required before Dropbox can be the default provider.
- **Several local trees per process** ("multi-pair", PLAN.md section 1). A second tree is still a second
  agent.
- **Full Dropbox sync to replace Maestral** (#134). Only the configured folders are synced with Dropbox.
- **Push-only (backup) replicas.** The config field is reserved; see open question Q3.
- **Client-side encryption of replicas** with rclone `crypt` (section 9.3, Q8).
- **Partial default provider** (a default with exclusions beyond `watcher.exclude`).
- **Redacting paths of sensitive folders** in logs, audit and MQTT. Paths are logged as today; contents never.
- **Per-provider windowed counters** (`counts`, `throughput`) in the status document. Per-provider gauges
  only (section 7).
- **Remote-side replication** (provider to provider without the local disk).

## 4. Quality drivers

1. **Failure isolation.** When Dropbox is unreachable, over quota or rejects its token for 24 hours, a
   local edit under `Documents/` reaches Drive within the same delay as today (debounce plus upload), the
   Drive pull keeps its 30 s cadence, and the memory held for the stalled replica stays under 2 MB. When
   Dropbox comes back, one replica pass brings it level.
2. **No cascade of losses.** When a provider reports the deletion of a whole replicated folder, or more
   deletions than the bisync guard allows, the other providers' copies stay in place, the guard is shown
   in `/status` and MQTT, and nothing is removed until the operator releases it. Every overwrite of
   differing content keeps the loser as `.old.<N>`.
3. **Convergence without loops.** After one edit of `Brain/note.md` on Dropbox, Drive holds the same bytes
   within one replica pass plus one push, and two further poll cycles of each provider make zero transfers.
4. **Footprint on the Pi 3B+.** With Drive plus one Dropbox replica of about 5,000 files: idle CPU is one
   remote listing and one local walk of the replicated folders every 5 minutes; resident memory grows by
   less than 30 MB during uploads [inferred, measured in M6]; journal writes grow only for replicated paths
   (one entry per covering provider).

## 5. Fit

**This needs an architectural increment.** The feature does not fit the current shape, because three
things are single today and must become per-provider: the remote (`Agent.rfs`), the journal and page token
(one bucket, one meta key), and the coordination lock (`bisyncMu`). Loop prevention also has to change
meaning: "this write is an echo" becomes "this write is an echo for provider A but news for provider B".

The increment is kept small:

- **Unchanged**: the watcher, the push syncer, the puller, bisync, conflict resolution and retention, the
  root guard, the trash and delete guard, `RemoteFS` and its mocks. Each provider runs today's engine,
  unmodified in its core logic.
- **New, small**: a provider registry and router (`internal/providers`), a scoped `RemoteFS` decorator
  (`rcloneclient.ScopedFS`), bucket views on the journal, and a per-provider engine in the wiring layer.
- **Changed seams**: the watcher's store adapter, `pumpWatcherEvents`, `Bisync` (a local scope), the push
  path (an optional pre-upload check), and `NextOldN` (allocation across providers).

The smaller options do not work: a second agent per provider on the same tree (section 11, alternative A)
breaks on the shared root marker and on uncoordinated `.old.<N>` names, and an rclone `union` remote
(alternative C) loses the Drive Changes API, hashes and failure isolation.

## 6. Proposed design

### 6.1 Model: local is the hub, every provider is a two-way peer

```
                 +-----------------------------+
   Drive  <----> | provider engine "gdrive"    |  default, scope [""]
   (Changes API) |  ScopedFS, journal bucket,  |
                 |  push queue, puller, bisync |
                 +-------------+---------------+
                               |
  local_root  <-- watcher --> router --> per-provider coalescing queues
  (one tree)       |                          |
                   |   shared: root guard, trash + delete guard,
                   |   path locks, bisync slot, stats, HTTP, MQTT
                               |
                 +-------------+---------------+
   Dropbox <---> | provider engine "dropbox"   |  replica, scope [Brain, KeePass,
   (listing poll)|  ScopedFS, journal bucket,  |          Home/Documents/Papiers]
                 |  push queue, scoped bisync  |
                 +-----------------------------+
```

- Each provider is an independent two-way peer **of the local disk**, never of another provider. There
  is no provider-to-provider path.
- The default is not "primary" in sync terms. It differs only in scope (everything) and in how it pulls (a
  change feed). A Dropbox edit to `Brain/note.md` is pulled to local by the Dropbox engine, and the
  resulting local write is pushed to Drive by the Drive engine.
- Each engine keeps its own journal, keyed by **local-relative path**. Loop prevention is per provider: a
  write is an echo for the provider whose journal records it, and news for every other covering provider.
- Each engine resolves conflicts against the local file with today's `newer_wins` algorithm. Because all
  providers converge on the local file, a conflict between Drive and Dropbox is resolved in two ordinary
  steps (section 6.8).

### 6.2 Configuration

The new `providers:` list replaces the top-level `remote:`. `local_root`, `rclone_config`, `watcher`,
`conflict`, `state`, `http`, `mqtt`, `logging` and `trash` stay global.

```yaml
local_root: /mnt/external/homedrive
rclone_config: /home/<user>/.config/homedrive/rclone.conf   # one file; one section per provider

providers:
  - id: gdrive
    remote: "gdrive:"
    default: true
  - id: dropbox
    remote: "dropbox:"              # App-folder app: the root is /Apps/<app>/ (Q1)
    pull:
      list_interval: 5m             # replica poll by listing (section 6.6)
    push:
      workers: 1
    bisync:
      max_delete_count: 20          # optional override of the global guard
    exclude: []                     # added to watcher.exclude for this provider only
    folders:
      - path: Brain
      - path: KeePass
      - path: Home/Documents/Papiers
        remote_path: Papiers        # optional; defaults to path
```

**Legacy form.** A config with `remote:` and no `providers:` is read as one default provider whose `id` is
the rclone section name (`gdrive` for `remote: gdrive:`). Setting both `remote:` and `providers:` is a
configuration error. No existing config has to change.

**Per-provider overrides.** `push.workers` (default 2 for the default, 1 for replicas), `push.retry`,
`pull.list_interval` (replicas only, default 5 min), `bisync.max_delete_count`/`max_delete_pct`, `quota`,
and `exclude`. Nothing else is overridable per provider. Changing `providers:` needs a restart, as
changing `remote:` does today; `/reload` reports it as not applied.

**Validation** (in `config.Load`, so the agent refuses to start with a clear error):

| Rule | Why |
|---|---|
| Exactly one provider has `default: true`, and it has no `folders:`. | One provider covers everything; a partial default is a non-goal. |
| `id` matches `^[a-z][a-z0-9_-]{0,31}$` and is unique. | It names a Bolt bucket, a meta key, MQTT payload values and `ctl` arguments. |
| No two providers use the same rclone section. | Two scopes on one account (`gdrive:` and `gdrive:Backup`) would make the default sync the replica's remote tree too: a loop. Different sections on one account cannot be detected; the docs warn about it. |
| `folders[].path` and `remote_path` are clean, relative, slash-separated, non-empty, with no `.` or `..` component, not excluded, and not the trash or root marker. | Same rules as `rcloneclient.ValidRemotePath` and `pathfilter`. |
| Within one provider, no folder equals or contains another, and no two `remote_path`s nest. | Overlap inside a provider has no meaning and breaks the path map. |
| Across providers, any nesting is allowed. | `Home/Documents` on one replica and `Home/Documents/Papiers` on another is legitimate; a path on three providers is legitimate. |
| A folder need not exist on either side at start. | It is created when either side gets content. |

Checked at startup, after the rclone sections are read:

- Each provider's backend `type` is on the allow-list (`drive`; `dropbox` from phase M5).
- The default provider's backend has a change feed: `drive` today. Dropbox can be the default only after
  M7. Polling a whole tree by listing every few minutes is not acceptable on the Pi.

### 6.3 The provider engine and the wiring

`cmd/homedrive` gains a `providerEngine` per provider, built by `newAgent` in a loop:

| Field | Built from | Notes |
|---|---|---|
| `rfs` | `ScopedFS(RcloneFS(remote), scope)` | A failed build of a **replica** leaves the engine in state `error`, retried with backoff (Q4). The default keeps today's fail-fast start (#86). |
| `journal` | `journal.Bucket(<bucket>)` (section 6.9) | |
| `mu` | its own `sync.RWMutex` | Replaces the global `bisyncMu`: a slow Dropbox pass never blocks Drive pushes. |
| `queue` | `providers.Queue` (section 6.5) | |
| `push` | `syncer.New(...)` with the provider's options | Unchanged type. |
| `puller` | `syncer.NewPuller(...)` | Default only, as today. |
| `bisync` | `syncer.NewBisync(...)` with `Scope` | Default: hourly full pass. Replica: scoped pass every `list_interval`. |
| `quota` | `internal/quota` monitor | Pauses pushes of **this** provider only (section 6.10). |
| `status` | per-provider gauges | Section 7. |

Shared by all engines: the watcher, the root guard (local root), the trash and delete guard, the stats
tracker (aggregate), the MQTT client, the HTTP server, a striped **path lock**, and a **bisync slot**.

- **Path lock** (new, `internal/providers.PathLocks`, 256 stripes hashed by path, fixed size): taken by
  `Puller.processChange` and by each `Bisync` diff application around every local mutation (download,
  local delete, conflict rename). Two engines can otherwise write the same local file at once (the Drive
  puller and a Dropbox pass both downloading `Brain/x`). One stripe is held at a time, always after the
  engine's own lock, so it cannot deadlock. Push only reads the local file and needs no lock, except when
  the pre-upload check (section 6.8) hands a path to conflict resolution, which takes it. `pushEntry`
  already detects a file that changed during upload.
- **Bisync slot** (a semaphore of 1): only one provider's bisync pass runs at a time, to keep two full
  walks off the Pi's disk and CPU together. A replica pass that cannot get the slot is skipped until its
  next interval; the default's hourly pass waits for the slot.

### 6.4 Scope and path mapping: `rcloneclient.ScopedFS`

`ScopedFS` is a `RemoteFS` decorator (about 200 lines) that makes a provider look exactly like today's
remote to the unchanged engine:

- **Paths in and out are local-relative.** `Brain/x.md` maps to provider path `Brain/x.md`, or to
  `Papiers/y.pdf` for local `Home/Documents/Papiers/y.pdf` with `remote_path: Papiers`. The mapping is a
  prefix rewrite. The default provider's scope is `[""]` and its map is the identity, so it behaves
  exactly as today.
- **Out-of-scope paths are invisible.** `List("")` is the concatenation of `List(remote_path_i)`,
  re-prefixed. `ListChanges` drops changes outside the scope. A write outside the scope returns
  `ErrOutOfScope`, a programming error the router never triggers.
- **Change IDs pass through** (`Change.ID`, the #163 deletion check).
- **Capabilities** come from the rclone `Fs` (`Features().CaseInsensitive`, `Hashes().GetOne()`), so the
  engine learns them without importing `fs/hash` [inferred: a value of type `hash.Type` returned by a
  method needs no import of its package].

### 6.5 Router and per-provider queues: loop prevention across providers

**Watcher echo check** (`watcherStoreAdapter`, no change to `internal/watcher`): an event is self-induced
only if **every** provider covering the path has a journal entry whose `local_mtime` matches the file. The
adapter returns the entry of the least-in-sync covering provider, or `nil` if any covering provider has no
entry. With one provider this is today's check.

**Router** (`internal/providers.Router`, replaces the body of `dispatchWatchEvent`):

| Watcher event | For each provider covering the path |
|---|---|
| create or write | Enqueue only if this provider's journal does not match the local mtime (the per-provider echo check). |
| remove | **Default**: enqueue, as today. **Replica**: do not enqueue. The replica's next scoped pass applies the deletion through the bisync delete guard (section 6.7). |
| `DirRename{from, to}`, both in scope | Enqueue the rename: one `MoveDir` on that provider plus one `RewritePrefix` in its bucket. |
| from in scope, to out of scope | Replica: nothing now; the next pass sees journaled files missing locally and deletes them, guarded. |
| from out of scope, to in scope | Replica: request an early pass (`ForceRun`), which uploads the new local-only files. The watcher does not emit per-file creates for a paired rename. |
| from contains a replica folder root | The replica root guard holds that folder (section 6.7). |

Writes are routed by comparing state, not by remembering who wrote: an engine that misses an event (crash,
overflow) is caught up by its next pass, the same way bisync covers missed events today.

**Coalescing queue** (`providers.Queue`, one per provider): a FIFO of pending items with a path index, so
repeated events on one path collapse into the last one. A `DirRename` is an ordering barrier: file events
are not coalesced across a rename that touches their prefix. The router **never blocks** on a queue. When
a queue holds `queue_cap` items (4096, about 1 MB of paths), further events for that provider are dropped
and the provider is marked `needs_resync`; its next pass is run as soon as the slot is free and clears the
mark. A per-provider pump goroutine moves items from the queue into that provider's `Syncer` channels and
blocks only that provider.

This changes the default provider too: today a full push channel applies back-pressure to the watcher;
afterwards it coalesces and, past the cap, falls back to bisync. That is the price of isolation (section 10).

### 6.6 Pulling: change feed for the default, listing poll for replicas

- **Default**: today's `Puller` with the Drive Changes API, under its own engine lock. Unchanged.
- **Replica**: no change feed in the first delivery. Its pull **is** its scoped bisync pass, every
  `pull.list_interval` (default 5 min). A pass walks only the replica's local folders and lists only their
  remote paths (`BisyncConfig.Scope`, a new field restricting `walkLocal`; `ScopedFS` restricts the
  listing). For 5,000 files on Dropbox that is about 5 listing calls (1,000 entries per page [#137]) and a
  local walk of 5,000 `stat`s, with no writes when nothing changed.

Why a listing poll and not a feed: it needs no Dropbox SDK, no cursor code (#137 estimated about 800
lines) and works for any rclone backend that can list. Its deletions pass through the bisync delete guard,
which the Changes API path does not have. It costs latency: up to 5 minutes for a change made on the replica
(Q2). The cursor feed (M7) removes that cost and is required for a Dropbox default.

### 6.7 Deletions and the guards

- **Deletions reach a replica only through its scoped pass**, never as an immediate push. The pass's
  `DiffLocalDeleted`/`DiffRemoteDeleted` handling (#152) applies them, and the bisync guard (#156) holds a
  pass whose deletions exceed the provider's thresholds or whose local or remote side looks empty.
- **Deletions made by homedrive locally are never echoed** (today's trash and delete guard, unchanged). A
  file Dropbox deleted, and homedrive trashed locally, reaches Drive through Drive's next hourly bisync
  (`DiffLocalDeleted`, guarded). Latency: up to one hour. Pulling a deletion from a replica and pushing it
  to the default at once would bypass every guard; that is the cascade driver 2 rules out.
- **Replica root guard** (new): before routing to a replica and before each of its passes, the engine
  checks each folder root. If the folder is missing locally **and** the provider's bucket has entries under
  it, the folder is held: nothing is pushed, pulled or deleted for it, the guard is reported
  (`guards.replica_roots`, MQTT `events/provider/folder_blocked`), and it clears when the folder is back or
  the operator removes it from the config. This covers `rm -rf Brain`, a rename of `Home` that carries
  `Home/Documents/Papiers` away, and a Drive-side deletion of `Brain` pulled to local. In each case the
  Dropbox copy survives until a person decides. The default provider keeps today's behaviour (Q10).
- **Delete-versus-modify across providers.** Dropbox deletes `x` while Drive modifies it. The Dropbox pass
  trashes local `x` (unchanged against the Dropbox journal). The Drive puller then downloads the modified
  `x` (no local file, so no conflict). The write is news for Dropbox, which uploads it. The modified copy
  survives everywhere.

### 6.8 Conflicts across providers

**Pre-upload check on replicated paths** (new, `syncer.WithPrePushCheck`). Today's push uploads without
looking at the remote [code: no `Stat` in the push path]. With one provider the lost-update window is one
poll interval. With fan-out it becomes systematic: a change pulled from Drive is pushed to Dropbox even if
Dropbox changed in the last 5 minutes. So, for any path covered by more than one provider, the push first
`Stat`s the remote and compares it with that provider's journal (hash when both sides have one, else mtime,
as `remoteChangedSince` does):

- Unchanged: upload as today.
- Changed: do not upload. Hand the `Stat` result to the provider's pull-side resolution, as if it were a
  `Change` (the puller's `processFileChange`, or bisync's conflict path for a replica), so `newer_wins`
  and `.old.<N>` apply.
- Missing remote with a journal entry: the remote was deleted while local changed; upload (delete versus
  modify keeps the modification).

Paths covered by the default alone keep today's push (Q5). The check costs one metadata call per push to a
replicated path. A small window between `Stat` and upload remains; rclone does not expose Dropbox's
`rev`-conditional upload [#137].

**Worked example.** `Brain/n.md` is edited on Drive at t1 and on Dropbox at t2 > t1.

1. The Drive puller downloads the t1 version. Drive's journal matches; Dropbox's does not.
2. The router enqueues `n.md` for Dropbox. The pre-upload check sees Dropbox changed since its journal.
3. Dropbox's resolution compares local (t1) with Dropbox (t2): Dropbox wins. The t2 version is downloaded;
   the local t1 version is kept as `Brain/n.md.old.1`.
4. Both local files are news for Drive: Drive gets `n.md` (t2) and `n.md.old.1`. Drive's pre-upload check
   passes, since Drive is unchanged since step 1.
5. Every provider now holds `n.md` (t2) and `n.md.old.1` (t1). Further passes make no transfer.

If t1 > t2, the local copy wins at step 3, the Dropbox version becomes `n.md.old.1` on Dropbox, the next
Dropbox pass pulls that loser down, and it spreads to Drive the same way. Either way one loser exists on
every provider.

**`.old.<N>` allocation across providers.** `NextOldN` must not pick a number another provider already
uses. A provider's journal view answers `Exists(p)` for the allocation as: an entry in **any** provider
bucket, or a local file at `p` (`os.Lstat`). Retention (`max_per_file`) runs per provider as today; a
pruned local loser echoes as a remove, which reaches replicas through their next pass.

### 6.9 Store: bucket per provider, zero migration

**Schema.** One Bolt file, as today. Each provider gets its own journal bucket and page-token key; the
legacy names stay with the provider that already uses them:

- Buckets: `journal` (the provider registered first, i.e. today's remote), `journal.<id>` for the others.
  Values keep today's `JournalEntry` JSON. The field `remote_md5` holds the provider's own hash type
  (MD5 for Drive, Dropbox `content_hash` for Dropbox); the Go field is renamed `RemoteHash` with the JSON
  tag kept, as #137 section 6.5 proposed.
- Meta keys: `page_token` (first provider), `page_token.<id>` (others).
- `stats` and `trash` buckets are shared and unchanged: statistics are aggregate, the trash is local.
- New meta key `providers.v1`, the registry. This contract must be exact:

```json
{
  "version": 1,
  "providers": {
    "gdrive": {
      "bucket": "journal", "token_key": "page_token",
      "remote": "gdrive:", "backend": "drive", "hash": "md5",
      "folders": [{"path": "", "remote_path": ""}],
      "seeding": []
    },
    "dropbox": {
      "bucket": "journal.dropbox", "token_key": "page_token.dropbox",
      "remote": "dropbox:", "backend": "dropbox", "hash": "dropbox",
      "folders": [
        {"path": "Brain", "remote_path": "Brain"},
        {"path": "Home/Documents/Papiers", "remote_path": "Papiers"}
      ],
      "seeding": ["Home/Documents/Papiers"]
    }
  }
}
```

**Code change.** `store.Journal` gains a bucket name; `OpenJournal` returns the `journal` view and
`j.Bucket(name)` returns another view on the same `*bolt.DB`. `Close` is valid only on the root view. Every
store function that takes a `*Journal` (`RewritePrefix`, `PruneOldSiblings`, `SweepOldFiles`, the trash
records) works on whichever view it gets, with no change in their logic.

**Reconciliation at start** (`providers.Reconcile`, one Bolt transaction, before any engine starts):

1. No `providers.v1` key: register the configured default under `journal` and `page_token`. This is the
   whole upgrade for an existing install; no entry is rewritten.
2. A configured provider absent from the registry: register a new bucket and key. All its folders are
   `seeding`.
3. A registered provider whose `remote`, `backend` or `hash` changed: refuse to start
   (`ErrProviderChanged`), naming `homedrive ctl provider forget <id>`. A journal for one account must never
   be read against another.
4. A folder added to a provider (or whose `remote_path` changed): add it to `seeding`.
5. A folder removed from a provider: delete that provider's journal entries under it, in the same
   transaction. **Neither the local nor the remote copy is touched.** A stale journal left behind would later
   make missing files look deleted.
6. A provider in the registry but no longer configured: left alone (its bucket is inert), logged at WARN,
   listed by `ctl provider list`; `ctl provider forget <id>` drops it.

**Downgrade.** An older binary ignores the extra buckets and meta and syncs only the default. After
re-upgrading, a replica's journal is stale but still a correct baseline for that provider: files deleted
meanwhile read as local deletions (guarded), new files as local-only, edited files as local changes
[inferred from the bisync classification in `bisync_classify.go`].

### 6.10 Failure isolation

| Failure on provider P | Effect on P | Effect on the others |
|---|---|---|
| Network down, 5xx, 429 | Push retries with backoff (per engine, today's `retry`); passes or polls fail and are retried at the next interval. Queue coalesces; past the cap, `needs_resync`. | None. |
| Quota full | `internal/quota` monitor of P pauses P's pushes, with hysteresis; P's pulls continue; `providers.P.state = quota_blocked`. | None. |
| Token revoked or refresh failing | Default: today's behaviour (fail fast at start #86, backoff for #67). Replica: engine `state = auth_failed`, rebuilt every 15 min doubling to 2 h; queue coalesces. | None. |
| Engine fails to build at start (replica) | `state = error`, retried as above; the agent starts. | None. |
| Permanent per-file refusal (name, size, case collision) | The path is recorded as skipped for P (bounded map, like `gdocSkips`), reported once, not retried until the local file changes. | None; other providers sync the file. |

The bounded parts per stalled provider: one queue (4096 items), one skip map (1024 entries), one engine.
Nothing grows with the duration of an outage.

`internal/quota` exists and is tested but is not wired into the agent today [code: its own doc comment
says "orphaned since Phase 10"; only `quota_used_pct` is cached for the status]. Phase M3 wires one monitor
per engine. A Dropbox Basic account holds 2 GB, so a full replica is a realistic case.

### 6.11 Adding a replica, removing one, changing the default

**Adding a replica folder (seeding).** The folder is in `seeding` (section 6.9). The replica's next pass
runs in seed mode for it:

- No deletion is inferred: with no journal there is no evidence that anything was deleted.
- A file on both sides with the same content (provider hash compared with a local hash of that type) is
  journaled without a transfer. This is #137's adopt-by-hash, needed because the maintainer's folders
  likely already exist on Dropbox.
- A file on both sides with different content goes through `newer_wins`, the loser kept as `.old.<N>`.
- A file on one side only is copied to the other. Remote-only files land locally, and then reach the
  default like any local file.
- When the pass ends without error, the folder leaves `seeding`. A failed or interrupted seed is resumed
  by the next pass.

The result is the union of both sides, nothing lost (Q6 offers "local wins" instead).

**Removing a replica or a folder.** Drop it from the config. Its journal entries are purged at start;
remote data is never deleted by homedrive. `ctl provider forget <id>` drops a removed provider's bucket.

**Changing the default** (for example Dropbox default, Drive replica of a few folders, once M7 exists).
This is only a change of scopes: Dropbox's scope grows to `[""]`, so the rest of the tree enters
`seeding` for Dropbox (a full upload); Drive's scope shrinks to its folders, so its other journal entries
are purged and its remote data stays. Buckets follow provider ids, not roles, so no data moves between
buckets. Google-native documents were never in the local tree in NAS mode (#208, #321, #325, #331), so
they stay on Drive only.

### 6.12 Provider rules: Google documents, names, case, sizes

- **Google-native files** exist only on Drive and never reach the local tree in NAS mode, so they are
  never replicated. The push-side skip (`ErrGoogleDocument`, #208, #331) is per engine: a local
  `cv/X.docx` shadowed by a Google Doc on Drive is skipped for Drive and uploaded to Dropbox normally.
- **Dropbox Paper documents**: skipped (`skip_exports=true` set in the rclone connection string, never by
  writing `rclone.conf` [#137 section 6.7]).
- **Case-insensitive providers** (`Features().CaseInsensitive`, true for Dropbox): reuse #137 section 6.8,
  scoped to that provider. On push, a local sibling that folds to the same name refuses the upload for
  that provider only (`reason: case_collision`). On a pass, local and remote maps are keyed by the folded
  path. Case-only renames are not propagated.
- **Names refused by the backend** (Dropbox: `desktop.ini`, `thumbs.db`, `.ds_store`, `icon\r`,
  `.dropbox`, `.dropbox.attr` [#137]): appended to that provider's excludes. Names over 255 runes and files
  over the backend's limit (Dropbox API about 350 GB [#137]) are permanent per-file refusals (section 6.10).
- **Hashes**: each bucket records its hash type. Local hashing for adopt and `sameContent` goes through a
  new `internal/contenthash` (MD5, and Dropbox's block SHA-256 in about 30 lines of stdlib [#137 section
  6.5]), replacing the two hard-coded MD5 helpers (`push_journal.go:fileMD5`, `bisync_classify.go:sameContent`).
- **Upload memory**: for Dropbox, `chunk_size=8Mi` through the connection string, so a replica with one
  push worker buffers about 8 MiB per upload instead of 48 MiB [#137].

### 6.13 Desktop mode

Not affected. Desktop mode has no local tree, no journal and no engine, so there is nothing to replicate
from. It keeps mounting the default Drive remote. Replicated folders reach the desktop through Drive,
which holds everything. Its NAS-config check reads only `local_root` and `rclone_config`
(`internal/desktop/checks_nas.go`) [code], both still top-level, so it needs no change. If the NAS default
later becomes Dropbox, desktop mode still mounts Drive; a Dropbox mount is out of scope.

## 7. Observability

- **Status document** (MQTT `homedrive/<host>/<user>/status`, `GET /status`), schema **2.4**, additive. A new
  `providers` object keyed by id: `{role, backend, state, folders, pending_up, needs_resync, last_poll,
  last_push, last_pull, last_error, auth, quota_used_pct, bisync, guards: {bisync_deletes, replica_roots},
  skipped}`. `state` is one of `running`, `paused`, `seeding`, `quota_blocked`, `auth_failed`, `error`.
  Top-level `auth`, `quota_used_pct`, `last_poll` and `guards.bisync_deletes` keep their meaning for the
  **default** provider, so existing Home Assistant templates keep working. Top-level `counts` and
  `throughput` stay aggregate and count per transfer: a file uploaded to two providers counts twice in
  `files_up`. Consumer guidance (status-v2 section 7): alert on any `providers.*.state` other than
  `running`, `paused` or `seeding`, and on any non-null guard.
- **Events**: unchanged topics; every payload gains `"provider": "<id>"` (a `Publisher` decorator per
  engine for map payloads, a `Provider` field on `BisyncEvent` and `DeleteBlockedEvent`). New:
  `events/provider/state` (state changes) and `events/provider/folder_blocked`.
- **Audit log**: every line gains `provider` (additive JSONL).
- **Logs**: every engine logger carries `provider=<id>`.
- **CLI and HTTP**: `ctl status` prints one line per provider. `ctl resync [--provider id]`, `ctl
  allow-deletes [--provider id]` (required when more than one provider is blocked), `ctl provider list`,
  `ctl provider forget <id>`. HTTP routes take `?provider=`; without it they act on the default, as today.

## 8. Resource cost on the Pi

| Item | Cost | Basis |
|---|---|---|
| Binary | +1.2 MB for `backend/dropbox` (20 packages, one new module: the SDK) | Measured in #137 on rclone v1.76.0; no size gate applies since #149. Re-measure in M5. |
| RSS, idle | one more rclone `Fs`, pacer and HTTP client, a few goroutines: about 5 MB | [inferred]; measure in M6. |
| RSS, uploading | `chunk_size` (8 MiB) per Dropbox worker, plus the queue (at most about 1 MB) | [inferred]; measure in M6. |
| CPU, idle | one scoped pass per replica per 5 min; zero between | Section 6.6. |
| API | about 5 listing calls per pass for 5,000 files; one `Stat` per push to a replicated path | [#137] page size 1,000. |
| SD writes | one Bolt write per covering provider per synced file; nothing on a pass that finds no change | Bolt writes only on `Put`/`Delete`. |
| inotify | unchanged: one watcher for the tree | |

## 9. Cross-cutting concerns

### 9.1 Security

- **Tokens**: all providers' tokens live in the one `rclone_config` file (rclone's config path is
  process-global, section 2), as separate sections. `tokenlock` already guards that file. homedrive never
  writes `rclone.conf` and logs section names only.
- **Least privilege**: register a Dropbox app with **App folder** access, confining the token to
  `/Apps/<app>/` [#137 research Q6b; confinement documented, not tested]. A Full Dropbox token can read
  and delete the whole account (Q1).
- **KeePass and Brain contents** are never logged, as for every file; hashing reads them only in memory.
  Paths are logged and published as today (non-goal: redaction).
- **Atomic downloads** (phase M0): a pull writes to a staging file and renames it into place. Without this,
  one engine can upload another engine's half-written download, so a truncated `.kdbx` could reach a
  replica.

### 9.2 Privacy

The legal documents (`homedrive/docs/legal/`) describe Google user data. Adding Dropbox as a destination
changes "where data goes": the privacy policy and terms must be updated and mirrored to the published copy
in the same session, per AGENTS.md (phase M5). The Google scopes do not change.

### 9.3 Encryption at rest

Not in this design. KeePass files are already encrypted by KeePass; Brain is plain notes. rclone `crypt`
is linked transitively through `drive` [AGENTS.md], so a `type = crypt` section may already be usable
[inferred: a linked package registers its backend in `init`; verify]. But a crypt replica has no plaintext
hash (comparisons fall back to mtime and size) and its change feed would report encrypted names. If wanted,
it fits as a listing-polled replica with a later phase and an explicit allow-list line (Q8).

### 9.4 Observability

Section 7. Per-provider gauges only; per-provider windowed counters are a non-goal.

### 9.5 Failure modes

Section 6.10, plus: a crash in the middle of a replica pass leaves its journal consistent per file (each
`Put` is one transaction) and the pass reruns; a crash during seeding leaves the folder in `seeding`; a
crash with items in a queue loses them, and the next pass recovers them (state-based routing).

### 9.6 Rollout and migration

- Upgrade: transparent (section 6.9 step 1). The first start writes `providers.v1`.
- Enabling a replica: create the Dropbox app and its `rclone.conf` section, add the provider, restart,
  watch `providers.dropbox.state` go from `seeding` to `running`.
- Rehearsal first: a separate instance per `homedrive/docs/live-testing.md`, with a scratch `local_root`,
  state, port and an App-folder app, never the live agent's tree (M6). A second Google account as a Drive
  replica can rehearse M3 before any Dropbox code exists.

## 10. Consequences

**Better**

- Critical folders exist on two or more providers, two-way, with loss-safe conflicts and deletions that
  cannot cascade.
- A second Drive account works as a replica with no new backend.
- Two latent single-provider issues get fixed on the way: non-atomic downloads (M0) and an unwired quota
  monitor (M3).
- Each engine is the existing, tested engine; most new risk sits in the router, `ScopedFS` and
  reconciliation, which are small and testable with `MemFS`.

**Worse**

- Changes made on a replica take up to `list_interval` (5 min) to arrive; deletions made on a replica
  reach the default within its bisync interval (1 h).
- The default's push queue no longer applies back-pressure to the watcher; past 4096 pending paths it
  falls back to a bisync pass.
- One `Stat` per push on replicated paths.
- `counts` count transfers, so replicated files count once per provider.
- One more third-party module (the Dropbox SDK, through `backend/dropbox`).

**Harder to change later**

- `providers.v1` and the bucket naming become a persisted contract.
- Provider ids appear in MQTT payloads, audit lines and `ctl` arguments; renaming one means `forget` and
  re-seed.
- The "deletions reach replicas only through guarded passes" rule shapes user expectations; making
  deletions immediate later would weaken driver 2.

## 11. Alternatives considered

**A. One agent per provider on the same local tree** (#137's profiles, plus an include filter per agent).
*Strongest form*: almost no engine change. Each agent's watcher sees the other's downloads as user edits,
so the hub model happens by itself; the failure domains are separate processes, so isolation is perfect.
*Why it loses*:
- Both agents own the root marker of `local_root` (#170): the second one sees a foreign identity and blocks
  [inferred from the root guard design, which stores one id per state DB].
- `.old.<N>` numbers are allocated from two journals that do not see each other: two losers can take the
  same name and one overwrites the other (driver 2).
- Two writers on one local file with no shared lock; deletions made by one agent's trash reach the other
  only by its hourly bisync, with no replica root guard.
- Two Go runtimes and two rclone stacks on a 1 GB Pi, two control ports, two status documents, and two
  `rclone.conf` files (tokenlock).
- homedrive has no include filter (`docs/migrating-rclone-filters.md`); it would have to be built anyway.

**B. Replicate provider to provider, outside homedrive** (`rclone copy gdrive:Brain dropbox:Brain` on a
systemd timer, or a cloud-to-cloud service). *Strongest form*: about 30 lines of unit files, no homedrive
code, and `copy --backup-dir` already gives a recoverable backup. *Why it loses*: it is one-way. Edits made
on Dropbox are overwritten or ignored, there is no conflict handling, no loop prevention, no MQTT, and a
third-party service would hold both tokens, KeePass included. **Kept as the honest cheap answer** if the
need is backup rather than two-way use (Q3).

**C. rclone `union` remote over Drive and Dropbox.** *Strongest form*: with create and action policies set
to "all", every write lands on every upstream; homedrive would see one remote and keep one journal.
*Why it loses*: the union is not a `*drive.Fs`, so the Drive Changes API path is lost; reads come from one
upstream chosen by policy, so a Dropbox-side edit is seen only by chance; no common hash exists between MD5
and Dropbox's hash, so no content comparison; per-folder scopes need one union per folder set; a write
fails or half-succeeds when one upstream is down, so there is no isolation (driver 1); and it adds
`backend/union` to the allow-list.

**D. One journal entry per path holding every provider's state.** *Strongest form*: one `Get` answers the
watcher's "all providers in sync?" question, and one transaction updates a path for every provider.
*Why it loses*: every existing entry would be rewritten (goal 5); every `Put` becomes a
read-modify-write shared by concurrent engines; values grow, and so do SD writes. Buckets give the same
information with no migration; the watcher check costs one `Get` per covering provider (usually two).

**E. Default primary, replicas as one-way mirrors of the default.** *Strongest form*: one two-way
relationship only, so no cross-provider conflicts. *Why it loses*: the folders in question are edited
through Dropbox clients today (other devices open them on Dropbox), and a mirror overwrites those edits.
Offered as a later per-provider `direction: push` option (Q3).

## 12. Impact on existing conventions

- **rclone allow-list** (AGENTS.md "rclone imports", PLAN.md section 10, `homedrive-rclone-import`
  skill, the CI grep): M5 adds `_ "github.com/rclone/rclone/backend/dropbox"` (or a named import if
  `dropbox.DbHashType` is referenced), in `internal/rcloneclient` only. The grep's exclusion becomes
  `rclone/backend/(drive|dropbox)"` with the closing quote, so `backend/dropbox/dbhash` and other
  sub-packages still fail. The same PR updates all four places. This needs the maintainer's explicit
  approval (Q9).
- **PLAN.md section 1** ("multi-pair sync" out of scope): kept. This is one tree with several remotes.
- **PLAN.md section 4.2 config**: `remote:` becomes the legacy form of `providers:`.
- **PLAN.md section 7.3 loop prevention**: generalized from "matches the journal" to "matches every
  covering provider's journal", and routing compares per provider.
- **Single `bisyncMu` (section 7.2)**: becomes one lock per engine, plus the bisync slot and path locks.
- **`RcloneFS` Drive-only cast**: becomes a backend check against the allow-list; Drive-only features
  (Changes API, root ID, Google-document handling) stay behind it.
- **Status contract**: schema 2.4, additive, following status-v2 section 12's rules.
- **MQTT publish-only**: unchanged.
- **Legal documents**: must change in M5 (section 9.2).
- **Phase numbering**: phases are named M0 to M7 to avoid colliding with PLAN's numbered phases, the
  desktop D-phases and #137's 17 to 22.

## 13. Reconciliation with the Dropbox design (#134, PR #137)

| #137 element | Here |
|---|---|
| Research note (API, hash, case, names, OAuth, limits, size) | **Reused** as the Dropbox reference. |
| Process per backend, `--profile`, second unit (its Phase 18) | **Dropped**: alternative A. |
| `changeFeed` seam and SDK cursor feed (its Phases 17 and 20) | **Deferred** to optional M7; replicas use the listing poll. |
| Typed remote hash, `remote_md5` tag kept, `internal/contenthash` (its section 6.5 and Phase 19) | **Reused**, per bucket instead of per database. |
| Case-insensitive rules, mandatory excludes, `chunk_size`, `skip_exports` (its sections 6.7, 6.8) | **Reused**, per provider (M5). |
| Adopt-by-hash for a pre-populated remote (its section 6.9) | **Reused** as seed mode (section 6.11). |
| Fail fast on a missing Dropbox `client_id`/secret (its section 6.6) | **Changed** for replicas: degrade (Q4). |
| Size-gate concerns | **Obsolete**: no binary size limit since #149. |
| Its section 15 items 6 and 7 (bisync non-recursive `List`, directory `MoveFile`) | **Resolved on main**: `List` is recursive (#135) and `RemoteFS.MoveDir` exists [code]. |
| Maestral replacement (#134's goal) | **Not covered**: only configured folders sync with Dropbox (Q11). |

## 14. Phased delivery

Each phase is one atomic PR on its own branch, with an issue (`homedrive-issue` skill), tests passing on
macOS and in the Linux VM (`orb run -m dev -- go test -race ./homedrive/...`), the allow-list grep, and the
arm64 binary size reported. Sizes are rough diff lines including tests.

| Phase | Scope | Size | Tests (all with `MemFS`/`FlakyFS`, no real provider) |
|---|---|---|---|
| **M0** Atomic downloads | `DownloadFile` writes into an excluded staging directory under `local_root` (same filesystem, not watched) and renames into place; startup cleans the staging directory. Value on its own: a crash mid-download today leaves a truncated file with a fresh mtime, which can later win as a local change [inferred from `download.go` and `detectConflict`]. | ~200 | Kill during copy (`FlakyFS` stream error) leaves the old file intact; rename produces one create event and no push echo (Linux VM, real inotify). |
| **M1** Provider model, no behaviour change | `providers:` config with legacy synthesis and validation; `Journal.Bucket` views; `providers.v1` registry and reconciliation; per-provider page-token key; `NextOldN` across buckets plus local disk; `JournalEntry.RemoteHash` rename (tag kept). The agent still accepts exactly one provider. | ~600 | Validation table cases; legacy `state.db` golden: opens, registry written, no entry rewritten; reconcile steps 1 to 6; existing suite unchanged except renames. |
| **M2** Engine per provider | `providerEngine`; per-engine lock; router, coalescing queue, pumps; watcher adapter "all covering providers"; path locks; bisync slot; `provider` in events, audit and logs. Still one provider in production config. | ~900 | Two `MemFS` providers wired by hand in tests: write routed only to the stale provider; echo suppressed when all match; queue coalescing and overflow sets `needs_resync`; `DirRename` barrier; one provider's `FlakyFS` blocked forever does not delay the other's push. |
| **M3** Scoped replicas (backend-agnostic) | `ScopedFS`; `BisyncConfig.Scope`; listing-poll loop per replica; seed mode and purge; replica root guard; pre-upload check on replicated paths; replica start degrade and rebuild; one `internal/quota` monitor per engine; more than one provider allowed. Live rehearsal possible with a second Google account. | ~1,100 | Propagation both ways and quiescence after two cycles; the conflict example of section 6.8 converges with one `.old.1` everywhere; delete versus modify; seeding: identical (zero transfers), different (newer wins), one-sided (union), no deletes; folder removal purges entries without remote calls; `rm -rf` of a replica folder holds it; Drive-side folder deletion leaves the replica copy; move into and out of scope; mass deletion on the replica held by its guard; quota full on the replica pauses only it; `.old.<N>` never collides across providers. |
| **M4** Observability | Status 2.4 `providers`; `/status`; `ctl status`, `resync`, `allow-deletes`, `provider list|forget`; new events; docs (`home-assistant.md`, README, `architecture.md`). | ~500 | Golden status documents for one and two providers; legacy fields unchanged for the default; HTTP routes with and without `?provider=`. |
| **M5** Dropbox backend | Allow-list change (AGENTS.md, PLAN section 10, skill, CI grep) in the same PR; backend detection from `rclone.conf`; case-insensitive handling per provider; `internal/contenthash` Dropbox hash; mandatory excludes; connection-string overrides; `MemFS` options for case folding and hash type; Dropbox setup doc; legal documents and their published mirror. | ~800 | Case collision refused for the case-insensitive `MemFS` only; folded pass keys; Dropbox hash against reference vectors (0 B, 1 B, 4 MiB, 4 MiB+1, 9 MiB); Google-doc shadow skipped for Drive and uploaded to the other provider; size and grep in CI. |
| **M6** Live validation and release notes | App-folder app, scratch instance per `live-testing.md`; checklist covering #137's unknowns that apply to listing (case, rounding of `client_modified`, rate limits, RSS while uploading, hash time on the Pi); `RELEASE_NOTES.md`. | ~300, docs | Filled checklist pasted in the PR. |
| M7 *(optional)* Dropbox cursor feed | #137 section 6.4 (`list_folder/continue`, `reset` to a full walk) as the replica's pull; required for a Dropbox default. | ~800 | #137 section 12 feed table. |

M0 and M1 can go in parallel. M3 needs M1 and M2. M5 needs M3. No PR makes Dropbox selectable before the
case and name rules exist (M5 delivers both together).

## 15. Stale or contradicting references found

1. `docs/architecture/ARCHITECTURE.md` does not exist. `homedrive/docs/architecture.md` says the rclone
   layer is "drive only", that a pull "Moved/renamed: move on local disk" (the pull path only downloads and
   deletes), that the store keeps an "old_suffix_index" (`NextOldN` scans the journal), that the HTTP
   endpoint has no authentication (`http.auth_token` exists), and describes quota push throttling that is
   not wired.
2. PLAN.md Phase 10 is marked done, but `internal/quota` is not wired into `cmd/homedrive`; its own doc
   comment says so. Only `quota_used_pct` is cached for the status [code].
3. PLAN.md section 16.2 lists a 6-method `RemoteFS`; the code has 11 [code].
4. PLAN.md section 17.1 still shows a 26,214,400-byte size gate and a drive-only grep, both superseded by
   AGENTS.md (#149, #234).
5. The comment above the `backend/drive` import in `rclonefs.go` says to keep it as the only backend import
   and to verify with `go tool nm`; AGENTS.md replaced both.
6. `DownloadFile` writes in place with `os.Create` (not atomic) [code]; the consequence after a crash is
   inferred (M0).
7. The push path uploads without checking the remote, so an edit made remotely within one poll interval of a
   local edit is overwritten without a conflict [code for the missing check; consequence inferred].

## 16. Confirmation

- M1's PR shows the existing test suite passing with no assertion changes other than the `RemoteHash`
  rename, plus a golden legacy `state.db` that opens without any entry being rewritten.
- A test asserts that in the two-provider fixture, after one edit on either side, two further cycles make
  zero `CopyFile`, `DownloadFile` and `DeleteFile` calls on either `MemFS` (quiescence).
- A test blocks one provider's `FlakyFS` indefinitely and asserts the other provider's push completes
  within the debounce plus one retry step.
- CI's allow-list grep accepts `backend/dropbox` only from M5 on, and rejects its sub-packages.
- Review questions for every phase:
  - Can any deletion reach a replica other than through its guarded pass?
  - Can the router block on a provider's queue?
  - Does any path reach a provider outside its scope (`ErrOutOfScope` must never fire in tests)?
  - Does any engine allocate `.old.<N>` from its own bucket only?
  - Is the default provider's behaviour unchanged for paths no replica covers?

## 17. Open questions for the maintainer

Each has options and a recommendation; nothing below is decided by this document.

1. **Dropbox access type.** (a) App folder: the token reaches only `/Apps/<app>/`; replicated folders live
   at `/Apps/<app>/Brain` etc., and other Dropbox clients must be pointed there. (b) Full Dropbox: reuse
   existing paths such as `/Brain`, but the token can delete the whole account. **Recommend (a)**, unless
   other devices must keep using today's Dropbox paths.
2. **Replica latency.** (a) Listing poll every 5 min (M3, no SDK). (b) Build the cursor feed (M7) now.
   **Recommend (a)**; build M7 only if 5 min proves too slow, or before making Dropbox the default.
3. **Push-only replicas** (`direction: push`, backup semantics, remote edits ignored and overwritten).
   (a) Not now. (b) Add in M3 (small: no pull, one-way pass). **Recommend (a)**; if backup is the real need,
   alternative B (`rclone copy` on a timer) is cheaper still.
4. **A replica that fails at start.** (a) The agent starts and the replica retries with backoff. (b) Fail
   fast like the default (#86). **Recommend (a)**: driver 1.
5. **Pre-upload check scope.** (a) Replicated paths only. (b) Every push, which also closes today's
   lost-update window on Drive, at one `Stat` per push. **Recommend (a)** now, (b) as a separate decision
   for the live agent.
6. **Seeding when both sides hold data.** (a) Union, `newer_wins`, no deletes. (b) Local wins every
   difference, the remote copy kept as `.old.<N>`. **Recommend (a)**.
7. **Deletions to replicas.** (a) Only through the guarded pass (latency up to `list_interval`, and up to
   1 h from a replica to the default). (b) Immediately, like writes. **Recommend (a)**: driver 2.
8. **Encryption.** (a) None; KeePass is already encrypted. (b) A later `crypt` replica phase.
   **Recommend (a)**.
9. **Allow-list.** Approve adding `backend/dropbox` (and the Dropbox SDK it brings) to the NAS-mode
   allow-list in M5? **Recommend yes**; the alternative, a homedrive-owned Dropbox client, was rejected
   in #137 (its alternative D).
10. **Replica root guard on the default too.** (a) No: the default keeps today's behaviour. (b) Hold the
    default's copy of a replicated folder whose root disappears. **Recommend (a)**; revisit after M6.
11. **#134 and PR #137.** Is full-Dropbox sync (Maestral replacement) still wanted? If not, close both as
    superseded by this design. If yes, it is a second agent with Dropbox as the default of another tree,
    after M7. **Recommend closing them**, keeping the research note.
12. **Counting.** (a) `counts` per transfer (a replicated file counts once per provider). (b) Per local
    file. **Recommend (a)**; it is what bytes on the wire mean.
