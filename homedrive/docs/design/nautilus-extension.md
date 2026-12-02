# Design: Nautilus extension for desktop mode (issue #153)

Status: **proposed** (2026-12-02), for maintainer review. Defines the extension and the
agent-side control API that D5 (#180) must ship. Architecture references:
`homedrive/PLAN.md` and `homedrive/docs/design/desktop-mode.md` (accepted, O1). API facts
come from `homedrive/docs/research/nautilus-and-vfs-api.md` (the "research note"). Its
VERIFIED, INFERRED and UNKNOWN labels are kept here. Claims this document adds are tagged
*(verified in code)* or *(inferred)*.

## 1. The ask

Ship a Nautilus extension with the desktop-mode package. Inside the desktop mount only, it
shows each item's sync state (emblems, an optional column) and offers Pin / Unpin. It talks
only to the running `homedrive mount` process, never to Drive. This document also fixes
the control API that the agent must expose for it (D5's contract).

## 2. Goals and non-goals

Goals:

- G1. Per-item state in emblems and an opt-in column: pending upload, pending download,
  conflict, sync issue, pinned, cached, not cached.
- G2. Pin / Unpin on files and folders, single and multiple selection. A refusal (80% rule)
  is shown to the user with its numbers.
- G3. Nothing appears outside the desktop mount. A NAS-mode `local_root`, a development
  instance's tree and every other folder stay untouched.
- G4. Nautilus never blocks on homedrive: no socket call and no file I/O inside the FUSE
  mount on the GTK main loop.
- G5. Mount-level state is visible: agent not running, Drive unreachable, quota, cache use.
- G6. Every table on both sides is bounded. NAS mode pays nothing at runtime.

Non-goals (each would have been nice):

- "Free up space" for one item: rclone exports no safe eviction (section 6.5).
- "Download now" as an action separate from pinning.
- A per-directory "status of everything in this folder" call. The batch call covers it.
- Push notifications for background events such as Drive going unreachable. Only the
  results of user actions are notified.
- Other file managers, a tray icon, a settings GUI, NAS mode (out of scope in the issue).
- Hiding the optional column from Nautilus' column chooser outside the mount. Nautilus
  offers no per-folder column list (6.4).

## 3. What exists today

*Verified in code on `main` (138fd90):*

- `homedrive mount` (D1) mounts with rclone `vfs` in `CacheModeFull` through `cmd/mount2`.
  It holds `mountlib.MountPoint.VFS` (`internal/desktop/mounter_rclone.go`).
- **Desktop mode starts no HTTP server yet**: `desktop.Run` does checks, mounts and waits
  (`internal/desktop/run.go`). The listener planned at desktop-mode.md §8.1 and §8.6
  (`127.0.0.1:6091`) is D5 work.
- `desktop.yaml` keys `mount_point` (default `~/GoogleDrive`; #213 will make it
  `~/HomeDrive`) and `runtime_dir` (default `$XDG_RUNTIME_DIR/home-drive`, fallback
  `<state dir>/run`) can both be overridden (`internal/desktop/config.go`, `paths.go`).
  `startupChecks` creates the runtime dir with mode 0700.
- The NAS-mode server (`internal/http`) binds `127.0.0.1:6090`. It checks a Bearer token
  only when `auth_token` is configured. Its routes are NAS-specific (`Deps` holds
  `Pausable`, `Resyncable` and so on).
- `homedrive/docs/live-testing.md` tells developers to give an isolated NAS-mode test
  instance `http.listen: 127.0.0.1:6091`. That is the port desktop-mode.md reserves for
  desktop mode.
- rclone v1.76.0 `vfs.New` takes `ChangeNotify` from `vfs.f.Features()` (`vfs/vfs.go:252-256`).
  A wrapping `fs.Fs` therefore sees the callback the VFS registers. `vfs/queue-set-expiry`
  exists (`vfs/rc.go:516`).
- `internal/oldsuffix.Matcher` has `IsOld`, `Base` and `TrimOne`.

Not merged and not started: D2 `GuardFs` (#177), D4 conflicts (#179), D5 pinning and
control port (#180), and #213 (mount point rename).

## 4. Quality drivers

The starting point is desktop-mode.md (fail fast, bounded resources, NAS mode unaffected).
This feature adds:

1. **Responsiveness.** A user opens a 10,000-file folder in the mount. Nautilus draws it
   as fast as without the extension, and emblems fill in within 2 s once the agent answers.
   If the agent hangs, Nautilus does not.
2. **Freshness.** A file is closed after a write. Its "pending upload" emblem appears within
   about 3 s and clears within about 1 s of the upload finishing. A remote change shows
   within the VFS poll interval (30 s default) plus about 1 s.
3. **Isolation.** With the desktop mount, a NAS-mode `local_root` and a test instance on
   one host and one user, only paths under the live desktop mount get any emblem, menu
   item or column value. Another local user can neither read item states nor pin.
4. **Bounded idle cost.** An idle desktop, with nothing transferring and Nautilus open, wakes
   neither process more than about once per 25 s for this feature. Every table has a fixed
   cap (6.8).

## 5. Fit

**It mostly fits, with one architectural increment.** The extension is a new client of the
agent's local control API, which desktop-mode.md §8.1 already plans. The increment is
inside that API:

- **Transport.** The control API should listen on a Unix socket in the runtime dir rather
  than on `127.0.0.1:6091` (6.6.1). The listener does not exist yet, so nothing has to be
  migrated. It still changes what D5's issue text says, so it is a maintainer decision
  (Q1).
- **Per-path state tables.** The agent needs bounded per-path tables fed by `GuardFs`, the
  pin store and rclone's upload queue, plus a change feed. desktop-mode.md exposes only
  aggregates (`vfs.VFS.Stats()`), so this is new state, owned by D5 and fed by D2 and D4.

The extension itself needs no change to any existing package.

## 6. Proposed design

### 6.1 Overview

```
Nautilus process (GTK main loop)                     homedrive mount (desktop mode)
  HomeDriveProvider  (Info/Menu/Column)                control server (internal/desktop/control)
    | dict lookups only, never I/O                      unix socket $RUNTIME/home-drive/control.sock
    v                                                    |-- /v1/mount     <- VFS.Stats, quota cache, GuardFs health
  Model (LRU state cache, live-file table)              |-- /v1/status    <- PinSet, QueueSnapshot, CacheProbe,
    ^ GLib.idle_add          | queue.Queue              |                    IssueTable, ConflictIndex, Inflight
  status worker thread  ---- batched POST ------------->|-- /v1/pin, /v1/unpin  -> pinner (D5)
  change watcher thread ---- long-poll GET ------------>|-- /v1/changes   <- ChangeRing (fed by all of the above)
                                                        '-- /v1/drive-link <- VFS.Stat + fs.IDer
  reads $RUNTIME/home-drive/desktop.json (tmpfs, written by the agent; never the mount)
```

### 6.2 Mount discovery and scoping

**Discovery file.** After a successful mount, the agent writes
`<runtime_dir>/desktop.json` with mode 0600, using write-to-temp then rename. While it
runs, it holds an exclusive `flock` on `desktop.json.lock`:

```json
{"schema":"1.0","api":"v1","pid":12345,"epoch":"4f1c9a2e","started_at":"2026-12-02T08:00:00Z",
 "mount_point":"/home/u/HomeDrive","socket":"/run/user/1000/home-drive/control.sock"}
```

- `mount_point` is the cleaned absolute path from config. The agent never sends a trailing
  slash, so the extension never hardcodes `~/HomeDrive`.
- `epoch` is a random ID per process start. The change feed uses it (6.6.4).
- The file is left in place on exit. The runtime dir is a tmpfs cleared at logout, and the
  extension tells a live agent from a dead one by whether the socket connects. So after
  a stop, the extension still knows where the mount was and can say "agent not running"
  there.
- The agent also writes a copy to `<state_dir>/desktop.json`. On a fresh login where the
  agent has not started yet, the extension reads that copy for `mount_point` only, so the
  empty mount-point folder still shows "agent not running" (Q9).
- A second desktop-mode instance that cannot take the lock does not write the file, and
  logs a WARN. The extension therefore binds to one instance only.

**Where the extension looks.** By default it looks in the default runtime dir, resolved
like `Env.RuntimeDir()`: `$XDG_RUNTIME_DIR/home-drive`, else
`${XDG_STATE_HOME:-~/.local/state}/home-drive/run`. The environment variable
`HOMEDRIVE_RUNTIME_DIR` overrides that. It is a test hook: Nautilus has to be restarted
with it (`nautilus -q` first). A user who overrides `runtime_dir` in `desktop.yaml` loses
the extension unless Nautilus sees the same variable. This is documented, not solved.

**Per-file check: lexical only.** For each `NautilusFileInfo`:

1. `file.get_uri_scheme() == "file"`, otherwise out of scope (research A7).
2. `p = file.get_location().get_path()`. The research note reads `get_location` as in-memory
   (INFERRED, A7). If `p` is None or not valid UTF-8, the file is out of scope.
3. In scope if `p == M` or `p.startswith(M + "/")`, where `M` is the discovered
   `mount_point`. The relative path is `p[len(M)+1:]`, or `""` for the root.

No `stat`, `realpath`, `os.path.exists` or `listdir` runs anywhere in the extension on a
path under `M`. A hung FUSE server would otherwise hang Nautilus. A folder reached
through a symlink or bind mount to the mount gets no emblems. That is accepted: resolving
it would need I/O inside the mount.

**Why other trees never match:**

- A NAS-mode `local_root` such as `~/gdrive` is not equal to `M` and has no `M + "/"`
  prefix.
- The `"/"` boundary keeps `~/HomeDrive2` from matching `~/HomeDrive`.
- D1's `CheckNASOverlap` already refuses a mount point that is, contains or sits inside a
  NAS `local_root` (`internal/desktop/checks_nas.go`), so the two trees are disjoint by
  construction.
- A development NAS-mode instance writes no discovery file. A test desktop-mode instance
  writes into its own `runtime_dir`, which the extension does not read without the test
  hook.

The Python unit tests pin each of these cases (section 11).

### 6.3 The extension

**Files.** One module, `homedrive_nautilus.py`, of at most 500 lines. The pure-Python parts
come first: path mapping, discovery, the Unix-socket HTTP client, the model and the
workers. The Nautilus provider class comes last, behind `try: import gi` so the unit tests
can import the module without Nautilus. If the module outgrows 500 lines, the pure part
moves to `/usr/share/homedrive/nautilus/` and the extension file adds that directory to
`sys.path`. The extension directory itself must not hold helper modules, because
nautilus-python imports every `.py` file there (research A1).

**Providers.** The extension uses `InfoProvider`, `MenuProvider` and `ColumnProvider`
(research A2, A4, A5).

- `update_file_info(file)` is the plain form and **always returns `None` (COMPLETE)
  synchronously**. It never returns IN_PROGRESS and never uses `update_file_info_full`.
  This avoids two problems: the per-directory serialization of IN_PROGRESS requests,
  where one request that never completes stalls that folder (research A2), and the
  unresolved argument order of `update_complete_invoke`. It follows Nextcloud's
  `syncstate.py` pattern (research A9). The call answers from the model. On a miss it
  enqueues the path and answers with nothing.
- `get_file_items(files)` and `get_background_items(folder)` build menus from the model
  only. They can run on many events, not just right-click (research A5), so they cost one
  dict lookup per selected file and never enqueue a path already in flight.
- `get_columns()` returns one column, `homedrive_status`, labelled "HomeDrive". Its value is
  set in `update_file_info` with `add_string_attribute`.

**Model**, touched only on the main loop:

- `states`: an LRU `OrderedDict` mapping each relative path to its last status and fetch
  time. Cap **20,000 entries** (about 5 MB, *inferred*: about 250 B per entry in CPython).
- `live`: a map from relative path to the `NautilusFileInfo` objects Nautilus asked about,
  so they can be invalidated later. Cap **20,000**, evicted LRU. Weak references if
  PyGObject wrappers support them (*to verify in implementation*; otherwise strong
  references under the same cap). An evicted file loses only its automatic refresh. The
  next `update_file_info` re-adds it.
- `inflight`: the set of paths enqueued but not answered, used for deduplication.
- `mount`: the last `/v1/mount` document and the connection state (`connected`,
  `agent_down`, `unsupported`).

**Threads.** Two daemon threads, and neither touches GTK:

- The **status worker** owns one connection. It drains a `queue.Queue` of paths and sends
  `POST /v1/status` when 500 paths are waiting or 50 ms have passed since the first one.
  It also runs pin, unpin and drive-link calls and refreshes `/v1/mount` every 30 s while
  connected.
- The **change watcher** owns a second connection and runs the long-poll loop (6.6.4).

Results go back to the main loop with `GLib.idle_add`. The research note leaves open
whether that is safe from a worker thread (research A6, item 9; *to verify in
implementation*). The fallback is a `GLib.timeout_add(100 ms)` on the main loop that drains
a result `queue.Queue` while work is pending, so it stays main-loop-only. Each idle callback
applies at most 200 results and calls `invalidate_extension_info()` only on files whose
displayed state changed. Larger result sets are spread over several callbacks, so no
single slice holds the main loop for long.

**Agent lifecycle as seen by the extension:**

- **Start of Nautilus.** The worker reads the discovery file once (the runtime dir is tmpfs,
  so this read is cheap and never touches FUSE) and connects.
- **Agent down.** The connection is refused, or two requests in a row time out after 5 s.
  The worker sets the state to `agent_down` and clears `states`, and the live files are
  invalidated in chunks of 200. Emblems disappear and the menus show the down label
  (6.4). The worker retries with backoff: 1, 2, 4 … up to 30 s. It also re-reads the
  discovery file (one `stat` on tmpfs) before each retry, so a new agent is picked up
  within one backoff step.
- **Agent start or restart.** The worker connects and reads `/v1/mount`. If `api` is not
  `v1`, the state becomes `unsupported`. A new `epoch` resets the change cursor, and the
  worker re-requests status for every live file in batches.

### 6.4 Presentation and degraded states

**States to emblems.** At most two emblems per item, one per group:

| Group | State (first match wins) | Emblem keyword (icon `emblem-<kw>`) | Column text |
|---|---|---|---|
| Activity | sync issue | `homedrive-issue` | "Sync issue: <short reason>" |
| | conflict (base has `.old.<N>` copies, or item is a copy) | `homedrive-conflict` | "Conflict (2 older copies)" / "Conflict copy" |
| | uploading or waiting to upload (file, or anything below a folder) | `homedrive-upload` | "Uploading" / "Waiting to upload" |
| | downloading or waiting to download | `homedrive-download` | "Downloading" / "Waiting to download" |
| Residency | pinned (self or inherited) | `homedrive-pinned` | "Pinned" / "Pinned (via folder)" |
| | fully cached | `homedrive-cached` | "Available offline" |
| | partly cached | none | "Partly cached" |
| | not cached | none | "Online only" |
| Mount root only | agent down / Drive unreachable | `homedrive-offline` | "Agent not running" / "Drive unreachable" |

- "Not cached" is the normal state of an on-demand mount, so it gets no emblem. An emblem
  on every file would be noise.
- The mount root item (the `~/HomeDrive` entry in the home folder view) shows the
  mount-level state, which makes the "agent not running" signal visible from outside the
  mount without breaking G3. The root is the mount (Q10).

**Icons.** homedrive ships its own seven SVGs as `emblem-homedrive-*.svg` in the hicolor
theme (6.10).

- Stock names are not a fit. `emblem-synchronizing` exists in Yaru and Adwaita, but nothing
  in either theme means "pinned" or "conflict" (research A3), and a mix of stock and own
  icons looks inconsistent.
- The freedesktop spec requires a hicolor fallback, and Yaru inherits hicolor explicitly
  (research A3).
- Nautilus silently drops an emblem whose icon is missing, apart from a `g_warning`. A
  missing icon therefore looks like "no state", and the manual checklist checks each
  icon.
- Whether GTK 4 searches `~/.local/share/icons` is UNKNOWN (research A3). This matters
  only for an install without the package.

**Column.** `get_columns` takes no folder argument, so Nautilus lists the column in its
chooser for every folder (research A4: extension columns feed the common column list). It
is **off by default**, and outside the mount its cells are empty. The issue says "optional
column", but it cannot be made to exist only inside the mount (Q5).

**Menus.** One submenu, "HomeDrive", on file items and on the folder background inside the
mount (submenus VERIFIED, research A5):

- `Keep offline (pin)`: shown when any selected item is not pinned.
  `Remove offline pin`: shown when any selected item is pinned itself.
- `Pinned via "<folder>"`: insensitive, shown instead of Unpin when the pin is inherited.
- `Sync issue: <code text>`: insensitive, at most 60 characters. Below it,
  `Show sync issue details`, which sends a notification with the full message.
- `Open in Google Drive`: single selection only.
- The background menu adds insensitive lines built from `/v1/mount`, for example
  "Cache 120 of 256 GiB, pinned 40 GiB", "Drive 1.2 of 2 TiB used", "3 uploads waiting".
- More than 100 selected items: `Keep offline (select at most 100 items)`, insensitive.
- If the cached pinned total is already at or above the pin limit, `Keep offline (pin space
  full: 205 of 205 GiB)`, insensitive.

**Degraded states, and a deviation from the issue.** The issue asks for menu items that are
"disabled, with a tooltip". Nautilus 50 never shows a menu item's `tip`. The property is
deprecated with "has no effect", and the files view reads only `label`, `menu`, `name` and
`sensitive` (research A5, VERIFIED). Proposed instead, and **the maintainer must accept
this deviation (Q4):**

- **Agent not running, or agent unsupported.** The whole submenu becomes one insensitive
  item, `HomeDrive: agent not running` (or `HomeDrive: agent version not supported`), so
  the reason is in the label. No emblems are shown except `homedrive-offline` on the mount
  root.
- **Status not yet known** (cache miss): one insensitive item, `HomeDrive: loading…`. The
  menu is rebuilt on later events (research A5), so the next right-click is complete.
- **Result of an action** (pin refused, pin failed, drive-link failed, sync issue
  details): a desktop notification sent by `notify-send` through a non-blocking
  `subprocess.Popen` from the status worker, with an argument list and no shell.
  - `notify-send` is installed on the target host. Whether it works from inside Nautilus is
    UNKNOWN (research A8).
  - `Gio.Application.get_default().send_notification` is not used, because Nautilus' app ID
    and registration are UNKNOWN (research A8).
  - If `notify-send` is missing (`shutil.which`), the result is logged and the reason shows
    in the next menu as an insensitive line, `Last pin refused: <reason>`, for 60 s.

Example refusal text: `Not pinned: "Photos" needs 180 GiB. Pinned items would use 230 GiB,
above the pin limit of 205 GiB (80% of the 256 GiB cache).`

### 6.5 Command set

| Command | Decision | Reason |
|---|---|---|
| Pin / Unpin | **Keep** | The one per-item setting in scope. Uses D5's pinner. |
| Show sync issue | **Keep** (insensitive label line plus a details notification) | The reason is needed to act on an issue. The status already carries the message. No new endpoint. |
| Open in Google Drive | **Keep** | Cheap. Gives access to sharing and to Drive revisions, which are the recovery path for conflicts (desktop-mode.md §8.5). The ID comes from `File.DirEntry()` plus `fs.IDer`, with no network call while the parent listing is fresh (research B6). The agent bounds the lookup (6.6.3). The extension opens `https://drive.google.com/open?id=<id>` with `Gio.AppInfo.launch_default_for_uri_async`. That this URL form works for both files and folders is *to verify*. |
| Download now | **Defer** | In CacheModeFull it means reading the whole file through the VFS (research B4). Without a pin, LRU evicts it again, so the lasting form of "Download now" is Pin. Adding it later is one endpoint that reads in chunks, never `VFS.ReadFile`. |
| Sync now | **Defer** | Its useful meaning is "retry this upload now" through `vfs/queue-set-expiry` (present in rclone v1.76.0, `vfs/rc.go:516`). D2 is expected to cut the 5-minute backoff after a reconnect globally (desktop-mode.md §8.4, trial finding). Revisit if per-item retry is still wanted after D2. |
| Free up space | **Cut** | No safe single-item eviction is reachable (research B3). `Cache.Remove` is unexported and cancels a dirty upload. `VFS.Remove` and `File.Remove` **delete on Drive** and must never be used for eviction. Deleting cache files behind the VFS races its in-memory item. Unpin then LRU gives the same result safely. Revisit only if rclone exports `RemoveNotInUse` or the O2 keep-set lands. |
| Show conflict copies | **Cut** | The copies are siblings named `<name>.old.<N>` in the same folder, already visible, and the column says "Conflict (2 older copies)". A command adds nothing. |

### 6.6 Agent control API v1 (D5's contract)

#### 6.6.1 Transport and security

**Recommendation (Q1): HTTP/1.1 over a Unix stream socket at
`<runtime_dir>/control.sock`, and no TCP listener by default.**

- **Access.** The runtime dir is 0700 (created so by `startupChecks`) and the socket is
  0600, so the kernel limits access to the user. As defence in depth, the server checks
  `SO_PEERCRED` and closes connections from any other UID.
- **Why not loopback TCP.** `127.0.0.1:6091` can be reached by every local user and by any
  web page in the user's browser. A no-CORS `POST` with a `text/plain` body is a "simple"
  request, so a page could pin a folder (*inferred* from standard browser behaviour).
- **No port collision.** live-testing.md already sends isolated test instances to 6091.
- **No token lifecycle.** There is no token to create, rotate or leak.
- **Client cost.** In Python the client is `http.client.HTTPConnection` with `connect()`
  overridden to open an `AF_UNIX` socket, about 10 lines of stdlib. In Go it is
  `net.Listen("unix", path)`, served the same way `internal/http.Server.Serve(ln)` serves
  a listener. `curl --unix-socket` works for debugging. `homedrive ctl` for desktop mode
  dials the socket through a custom `DialContext`.
- **Start-up.** A stale socket is unlinked only after the agent holds the token lock and
  the discovery lock. A socket path longer than 107 bytes fails start-up with a clear
  error.
- **The rejected alternative** is TCP on `127.0.0.1:6091` with a per-start 32-byte token in
  `<runtime_dir>/control.token` (0600), required on every request (section 7, A1). If the
  maintainer keeps TCP, this API is unchanged and only the transport and an
  `Authorization` header are added.

Requests and responses are JSON (`Content-Type: application/json`). Errors extend the NAS
server's shape: `{"error": "<human text>", "code": "<machine code>"}`. Conventions follow
status-v2.md §5.3: timestamps are RFC3339 UTC with `Z` at second precision; absent values
are `null`, never `""`; the minor version gets additive changes and the major gets
breaking ones. Paths are relative to the mount, `/`-separated, UTF-8, with no leading `/`,
no `.` or `..` segment, and at most 4,096 bytes; `""` is the mount root. Paths in
responses are fine here because the channel is private to the user, unlike MQTT, where
status-v2.md publishes codes only.

#### 6.6.2 Endpoints

| Method, path | Request | 200 response | Other statuses | Limits |
|---|---|---|---|---|
| `GET /v1/mount` | none | mount document (below) | 503 `starting` | none |
| `POST /v1/status` | `{"paths":[...]}` | `{"epoch","seq","items":[...]}` in request order | 400 `bad_request`, 413 `batch_too_large` | **500 paths**, body ≤ 1 MiB, handler deadline 2 s |
| `POST /v1/pin` | `{"paths":[...]}` | `{"pinned":[...],"pinned_bytes","pin_limit_bytes"}` | 409 `pin_limit` / `inside_pin`; 404 `not_found`; 503 `sizing_timeout`, `drive_unreachable` | 100 paths; all or nothing; deadline 20 s |
| `POST /v1/unpin` | `{"paths":[...]}` | `{"unpinned":[...],"pinned_bytes"}` | 409 `pinned_by_ancestor` (with `ancestor`); 404 `not_pinned` | 100 paths; all or nothing |
| `GET /v1/changes?epoch=E&since=N&wait=25` | none | `{"epoch","seq","resync":bool,"changes":[{"seq","path","kind"}]}` | 400 `bad_request`; 429 `too_many_waiters` | `wait` ≤ 25 s; ≤ 8 concurrent waiters; ≤ 512 changes per response |
| `GET /v1/drive-link?path=P` | none | `{"id","url"}` | 404 `no_id` (not uploaded yet); 503 `busy` / `timeout` | 1 lookup at a time; deadline 5 s |
| `GET /healthz`, `GET /metrics` | as in NAS mode | | | |

D5 serves desktop-mode.md §8.1's `/status`, `/pin` and `/unpin` as `/v1/mount`, `/v1/pin`
and `/v1/unpin`. Per the brief the API path is versioned, so the unversioned names are not
kept.

**Mount document** (`/v1/mount`; `schema` "1.0"):

```json
{"schema":"1.0","api":"v1","epoch":"4f1c9a2e","ts":"2026-12-02T09:00:00Z","version":"0.3.0",
 "state":"mounted","mount_point":"/home/u/HomeDrive",
 "features":["pin","cache","upload","issue","conflict","download","remote_changes","drive_link"],
 "drive":{"reachable":true,"last_ok":"2026-12-02T08:59:58Z","last_error":null},
 "quota":{"used_bytes":1288490188800,"total_bytes":2199023255552,"refreshed_at":"2026-12-02T08:55:00Z"},
 "cache":{"used_bytes":128849018880,"cap_bytes":274877906944,"files":5123,"out_of_space":false,
          "pinned_bytes":42949672960,"pin_limit_bytes":219902325555},
 "uploads":{"queued":3,"in_progress":1,"retrying":0}}
```

- `features` lists the status fields this build can compute (6.9). The extension shows only
  those.
- `state` is one of `starting`, `mounted`, `stopping`.
- `drive.reachable` is `null` without D2.
- `quota` is `null` until the first refresh. It is cached and refreshed at most every
  5 minutes, never fetched live per request (the status-v2 rule).
- `pin_limit_bytes` is `floor(0.8 × cap_bytes)` (desktop-mode.md §8.2).

**Status item:**

```json
{"path":"Docs/report.odt","type":"file","pin":"inherited","pin_root":"Docs","cache":"partial",
 "transfer":"upload_queued","conflict":{"role":"base","copies":2},
 "issue":{"code":"upload_failed","op":"upload","since":"2026-12-02T08:41:07Z","tries":7,
          "message":"googleapi: Error 403: The user's Drive storage quota has been exceeded."},
 "below":null}
```

| Field | Values | `null` means |
|---|---|---|
| `type` | `file`, `dir`, `unknown` (not in the VFS listing; the agent never lists the remote for this call) | |
| `pin` | `self`, `inherited`, `null` | not pinned |
| `pin_root` | the pinned path, when `pin` is `inherited` | not inherited |
| `cache` | `full`, `partial`, `none` | unknown (`cache` absent from `features`, unreadable metadata, or a directory) |
| `transfer` | `uploading`, `upload_queued`, `downloading`, `download_queued` | nothing in flight |
| `conflict` | `{"role":"base","copies":n}` or `{"role":"copy","base":"<name>"}` | no conflict |
| `issue` | `{code, op, since, tries, message}`. `code`: `upload_failed`, `upload_retrying`, `download_failed`, `conflict_unresolved`, `refused`. `message` ≤ 256 B, or `null` when the source has none. | no issue |
| `below` | directories only: `{"uploads":n,"issues":n}` from the descendants | not a directory, or nothing below |
| `error` | `invalid_path` (only on that item; the other fields are absent) | |

A field whose source is not in `features` is always `null`. The extension treats it as
unknown and draws nothing for it.

#### 6.6.3 Bounding the calls

- `/v1/status` reads only in-memory tables plus one small file read per path for `cache`
  (6.7). It never calls `VFS.Stat` and never lists Drive.
- `/v1/pin` must size a folder, which may need listings. It runs under a 20 s deadline.
  When the deadline passes it answers 503 `sizing_timeout` and pins nothing (Q8).
- `/v1/drive-link` calls `VFS.Stat`, which may re-list stale parents (research B6). It runs
  in one goroutine guarded by a semaphore of 1, with a 5 s deadline. The handler gives up
  on the goroutine after 5 s but the goroutine runs to completion, so no more than one is
  ever pending.

#### 6.6.4 Change delivery: long-poll

**Decision: long-poll on a bounded ring with an epoch and sequence numbers.**

- **The ring.** A `ChangeRing` keeps the last **1,024 records or 256 KiB of path bytes**,
  whichever is reached first. Each record is `{seq, path, kind}`. `seq` increases by 1
  within an epoch.
- **Kinds.**
  - `item`: the state of `path` may have changed. The client refetches it and its
    ancestors.
  - `subtree`: everything under `path` may have changed, for example after a pin or unpin
    of a folder.
  - `cache`: cache residency may have changed anywhere. It is emitted when `diskCache.files`
    or `bytesUsed` falls between two cache-poll ticks, which is the only sign of an
    eviction (research B2 and B3: eviction is internal to rclone). The client refetches
    every live item.
- **Coalescing.** Writers append under a mutex. A 250 ms coalescing window drops duplicate
  `(path, kind)` records before waiters are woken.
- **A request** returns at once when records newer than `since` exist, otherwise after
  `wait` seconds with an empty list.
- **Resync.** The response says `"resync": true` and carries no records when `epoch`
  differs from the agent's (a restart) or when `since` is older than the oldest kept
  record (an overflow). On resync the client drops `states` and refetches every live item.
  This makes overflow safe and cheap.

**Why long-poll:**

| | Polling with backoff | **Long-poll** | Server-sent events |
|---|---|---|---|
| Latency | the poll period (1-2 s to meet driver 2) | under 300 ms after coalescing | under 300 ms |
| Idle wake-ups | 1 per period in both processes (43,200 a day at 2 s) | 1 per 25 s | 1 keep-alive per about 25 s |
| Python stdlib client | trivial | trivial: one complete JSON per response, plain `http.client` timeout | manual `text/event-stream` parsing, partial-read handling, a keep-alive watchdog |
| Go server | trivial | a condition variable and a deadline | `http.Flusher`, a goroutine and keep-alives per stream |
| Overflow | the client diffs whole snapshots (expensive) | explicit `resync` | needs the same cursor or resync scheme, sent inside the stream |
| Reconnect | none needed | each request is independent | `Last-Event-ID` handling |

Polling fails driver 4, the idle cost. SSE gives the same latency as long-poll but costs
more code on both sides with no gain at one client.

### 6.7 Where each state comes from

| State | Source in the agent | Phase | Bound | Freshness |
|---|---|---|---|---|
| pinned / inherited | D5 pin store (Bolt). In memory: the set of pinned paths. Lookup walks the ancestors of the path (depth ≤ 64). | D5 | ≤ 256 pinned roots (D5 limit, *proposed*) | immediate (`subtree` record) |
| pin numbers | pinner: pinned total from listings (desktop-mode.md §8.2), cap from config | D5 | none (scalars) | on change |
| `upload_queued` / `uploading` | `rc.Calls.Get("vfs/queue").Fn` in process (research B1, `fs/rc` allowed in `internal/desktop`), polled **every 2 s only while `VFS.Stats()` shows uploads queued or in progress, or the last snapshot was not empty**. Otherwise one `Stats()` call every 10 s. The snapshot is diffed into `item` records and kept as a map plus the set of ancestor directories (for `below.uploads`). | D5 | snapshot ≤ **10,000** entries. Beyond that, `transfer` is `null` for paths not in the copy and `uploads` in `/v1/mount` stays exact. | ≤ 2 s after close. A file open for writing is not queued until it is closed (research B1), so it shows nothing before then. |
| `upload_retrying` (issue without text) | `tries ≥ 2` in the same snapshot | D5 | same | ≤ 2 s |
| `upload_failed` with message | `GuardFs` records the error of each failed `Put`/`Update` per path. Cleared on that path's next success. rclone does not store the text (research B7). | D2 | `IssueTable`: LRU **1,000** paths, message truncated to 256 B (≤ about 400 KiB) | immediate |
| `download_failed` | `GuardFs` `Object.Open` / read error per path | D2 | same table | immediate |
| `downloading` | `GuardFs` counts open read streams per path (`Object.Open` until `Close`) | D2 | `Inflight`: ≤ **1,024** paths. A larger set is dropped and the status falls back to `null`. | immediate |
| `download_queued` | the pinner's warm-up queue: pinned files waiting to be read fully (desktop-mode.md §8.2) | D5 | the pinner's own bounded queue | on enqueue and dequeue |
| conflict, role `base` / `copy` | **`GuardFs` observes `List(dir)` results**: per directory, the set of base names that have a sibling matching `oldsuffix.IsOld` with `Base` = that name, plus a count. D4 adds entries at once when it creates a copy. Only directories with at least one copy are stored. | D2 (listing), D4 (immediate) | `ConflictIndex`: ≤ **4,096** directories, ≤ **32,768** names. On overflow, the least recently listed directories are evicted and a `truncated` flag makes misses answer `null` (unknown) instead of "no conflict" until restart. | on the next VFS listing of the parent (dir cache time or `ChangeNotify`) |
| `cache`: `full` / `partial` / `none` | `CacheProbe` reads rclone's per-file metadata at `<cache.dir>/vfsMeta/<remote>/<path>` (JSON `Info{ModTime, ATime, Size, Rs, Fingerprint, Dirty}`, `vfs/vfscache/item.go:76-84`). Missing file: `none`. `Rs` covering `[0, Size)`: `full`. Otherwise `partial`. The path root comes from `VFS.Stats().diskCache.pathMeta`. | D5 | no table: one read of at most 64 KiB per path per request; a larger metadata file is treated as unknown | as of rclone's last `_save` of the item; may lag an open file (*inferred*) |
| remote changes | `GuardFs.Features()` wraps `ChangeNotify` so the VFS callback is chained: homedrive sees each `(path, EntryType)` the backend reports, appends an `item` record, then calls the VFS's callback unchanged. That the VFS uses the wrapper's `Features()` is verified (`vfs/vfs.go:252-256`). That the wrapping works end to end is *inferred*, to verify in D2. | D2 | ring (6.6.4) | VFS poll interval (30 s) |
| `drive.reachable` | `GuardFs` outcome of its last remote call (D2's bounded timeouts) | D2 | scalars | immediate |

**`vfsMeta` is an internal rclone format, not a stable API.** The research note reads it as
internal (B1 and B2: stability UNKNOWN). It can change in any rclone release. The
mitigations:

- `CacheProbe` is a single small adapter in `internal/desktop`.
- A test pins its behaviour against the rclone version in `go.mod`: a local-backend VFS
  reads part of a file and then all of it, and the test asserts `partial` then `full`.
  A dependabot bump of rclone that changes the format fails CI instead of drawing wrong
  emblems.
- Any parse error yields `null` (unknown), never a guess.

The honest alternative is to cut cached and not-cached states (section 7, A3). Q3 asks the
maintainer to accept the dependency.

**"Pending download" is narrow on purpose.** rclone's VFS has no download queue (research
B4). The state means only two things: the pinner has a pinned file queued for a full read,
or a read stream is open now. An uncached file in a folder that nobody has opened is "Online
only", not "pending download" (Q6).

### 6.8 Resource budget

**Agent side, desktop mode only.** Everything lives in `internal/desktop` and its
subpackage `control`, started only by `homedrive mount`. NAS mode creates none of it, so it
costs NAS mode nothing at runtime. NAS mode links a little more code (the binary grows by a
few tens of KiB, *inferred*; the arm64 figure goes in the PR, per AGENTS.md).

| Table | Cap | Worst-case memory (*inferred*) |
|---|---|---|
| ChangeRing | 1,024 records / 256 KiB paths | about 300 KiB |
| IssueTable | 1,000 paths, 256 B messages | about 400 KiB |
| Upload queue snapshot plus ancestor set | 10,000 entries | about 3 MiB |
| ConflictIndex | 4,096 dirs / 32,768 names | about 3 MiB |
| Inflight downloads | 1,024 | about 100 KiB |
| Long-poll waiters | 8 | 8 goroutines |
| Pending drive-link lookups | 1 | 1 goroutine |

The total is under about 8 MiB in the worst case and a few KiB when idle. Idle CPU: one
`VFS.Stats()` call every 10 s and one long-poll wake-up per 25 s per client. On a
Pi-class arm64 board this is still near zero, although desktop mode targets a desktop.

**Nautilus side.**

- Model about 5 MB plus live table references. Two threads, idle in a blocking read.
- **Opening a folder of 10,000 files:** 10,000 `update_file_info` calls, each a lexical
  check and a dict lookup (microseconds), then about 20 `POST /v1/status` calls of 500
  paths each, sent over 1-2 s.
- Agent cost for that burst: 10,000 metadata `open()` calls, most of them ENOENT for
  uncached files, plus map lookups. Response about 150 B per item, about 75 KB per batch.
- About 10,000 invalidations, spread over about 50 idle callbacks, then 10,000
  `update_file_info` calls answered from the model.
- At rest: one long-poll every 25 s and one `/v1/mount` every 30 s.

### 6.9 Dependencies on unmerged work

- **#180 (D5), required.** It brings the listener, the discovery file, `/v1/*`, the pin
  store, the pinner and the 80% rule. Without D5 the extension can only report "agent not
  running". This document is D5's API contract. D5 should land the API with the fields it
  can fill (`pin`, `cache`, `upload`, `upload_retrying`, `download_queued`, mount
  document), and later phases add `features` entries without changing the API version.
- **#213 (mount point rename), not required.** The extension reads `mount_point` from the
  discovery file, so either default works.
- **#177 (D2 `GuardFs`), optional.** It brings `issue` with a message, `downloading`,
  `conflict`, `remote_changes` and `drive.reachable`.
- **#179 (D4), optional.** It makes conflicts that homedrive creates visible at once, without
  waiting for a re-list.

| Merged | `features` | The extension shows |
|---|---|---|
| D5 only | `pin`, `cache`, `upload`, `drive_link` | pinned, cached / partial / online only, waiting to upload / uploading, "upload retrying (try N)" without a reason, mount-level quota and cache |
| plus D2 | adds `issue`, `download`, `conflict`, `remote_changes` | sync issues with a reason, downloading, conflicts seen in listings, Drive unreachable |
| plus D4 | same | conflicts appear immediately after resolution |

**The extension can ship after D5 alone with the reduced set** (the first row). It reads
`features` and never draws a state the agent cannot compute.

### 6.10 Packaging

- **Recommendation (Q2): a second, small package, `homedrive-nautilus`.** It is built from
  the same goreleaser config as a second `nfpms` entry with no binary (`meta`/contents
  only; whether goreleaser builds it without a binary is *to verify*). It
  `Depends: homedrive (= <same version>), python3-nautilus` and `Recommends:
  libnotify-bin`. It installs:
  - `homedrive/nautilus/homedrive_nautilus.py` →
    `/usr/share/nautilus-python/extensions/homedrive_nautilus.py`. That is the system
    extension directory (research A1, VERIFIED from `nautilus-python.pc`).
  - `homedrive/nautilus/icons/emblem-homedrive-*.svg` →
    `/usr/share/icons/hicolor/scalable/emblems/`. Whether Ubuntu's hicolor `index.theme`
    lists `scalable/emblems` is *to verify*. If it does not, use `scalable/status`. The
    icon cache is refreshed by the hicolor dpkg trigger (*inferred*).
- **Why not `Recommends: python3-nautilus` on `homedrive` itself, as the issue says.** apt
  installs Recommends by default, and `python3-nautilus` depends on
  `libnautilus-extension4` and `gir1.2-nautilus-4.1` (research A1). A plain
  `apt install homedrive` on a headless Pi NAS would then pull Nautilus and GTK
  libraries, and AGENTS.md asks for a Pi that also runs other workloads. This is a
  deviation from the issue text.
- **`postinst` hint.** It prints: `HomeDrive Nautilus extension installed. Restart Files to
  load it: nautilus -q`. Nautilus cannot reload an extension (research A1). postinst runs
  as root and must not kill user processes.
- **User install without the package** (`make install-user`): `~/.local/share/
  nautilus-python/extensions/` (research A1). Icons in `~/.local/share/icons/hicolor/` are
  UNKNOWN to work (research A3), so the docs tell such users to also copy the icons to
  `~/.icons/hicolor/`, which the spec lists. That is *to verify*.

## 7. Alternatives considered

- **A1. Loopback TCP `127.0.0.1:6091` with a token file** (keeps D5's issue text).
  - Strongest form: one transport for everything; `curl` and Prometheus scraping work
    unchanged; the token file in a 0700 runtime dir gives per-user access; the Python
    client needs no socket subclass.
  - Why it loses: unless every request carries the token, other users and browser pages
    can reach a server that mutates state. Supporting the token adds a lifecycle (create,
    rotate, file-read race at start-up). The port collides with the documented test-
    instance port. The Unix socket gives the same access control with less code. Metrics
    scraping is not a goal of desktop mode: MQTT carries its entities (desktop-mode.md
    §8.6).
- **A2. A D-Bus session service instead of HTTP.**
  - Strongest form: GNOME-native; the session bus already restricts access to the user;
    signals give push without long-poll; `Gio.DBusProxy` async calls integrate with the main
    loop without threads, through `gi`, which nautilus-python already loads.
  - Why it loses: the agent would need a new Go D-Bus dependency in a module that keeps
    dependencies minimal. `homedrive ctl`, `curl` and the Go handler tests would lose their
    simple HTTP surface. The issue asks for the agent's local control port, which
    desktop-mode.md has already planned as HTTP.
- **A3. Cut cached, partial and not-cached states instead of reading `vfsMeta`.**
  - Strongest form: no dependence on an internal rclone format; pinned versus online only
    is what users act on; less code.
  - Why it loses: the issue asks for cached and not cached explicitly. "Will this open
    offline?" is the main question on an on-demand mount. The dependency is contained in
    one adapter, a version-pinned test and a `null` fallback. It is kept as the fallback
    if Q3 is answered "no".
- **A4. IN_PROGRESS asynchronous `update_file_info` (the API's intended async path).**
  - Strongest form: no invalidate round trip, and emblems arrive with the first paint.
  - Why it loses: Nautilus runs one IN_PROGRESS request per directory at a time, so a
    10,000-file folder would take 10,000 sequential round trips. A lost reply stalls the
    folder with no timeout found (research A2). The argument order of
    `update_complete_invoke` is unresolved.
- **A5. Do not build the extension: `homedrive ctl pin` plus Nautilus scripts.**
  - Strongest form: no code in the Nautilus process, so no risk to its main loop; scripts
    already appear in the context menu.
  - Why it loses: scripts appear in every folder (fails G3) and give no emblems or status
    (fails G1). `homedrive ctl pin` is still worth having for the terminal; D5 can ship it.

## 8. Consequences

Better:

- Users see what is local, pinned, waiting or broken without a terminal.
- The control API also serves `homedrive ctl` in desktop mode and later MQTT entities.
- Unix-socket transport removes a cross-user and browser attack surface the TCP plan
  had.

Worse:

- A Python component inside another program's process. A bug there can degrade Nautilus.
  Mitigated by the no-I/O rule and its test (section 11).
- A dependency on rclone's internal `vfsMeta` format.
- Two packages instead of one.
- The column is visible in Nautilus' chooser everywhere.

Harder to change later:

- The `/v1` field names and the `features` mechanism. Additive changes are cheap; a
  rename is a `v2`.
- The discovery-file location, which the extension and the agent must agree on across
  versions. The package pins equal versions.

## 9. Cross-cutting concerns

- **Security.** Unix socket in a 0700 dir, socket 0600, peer UID checked. All requests
  are validated: path rules, batch caps, body limit 1 MiB, `ReadHeaderTimeout` as in
  `internal/http`. Pin and unpin are the only mutations. No endpoint deletes, evicts or
  writes user data. The extension builds the Drive URL only from an ID that matches
  `^[A-Za-z0-9_-]{10,}$` and spawns `notify-send` with an argument list, never a shell.
- **Privacy.** Paths cross only the private socket. `issue.message` is truncated to 256 B,
  as in status-v2. Neither side logs file contents. The agent logs paths only at DEBUG.
  The extension logs only connection state changes (`HOMEDRIVE_NAUTILUS_DEBUG=1` for
  more). No new data goes to Google, so `docs/legal/` is not affected (*inferred*: the
  Drive link is opened by the user's browser). Recheck at review.
- **Observability.** Agent: slog JSON with `op=control`. Counters in `/metrics`:
  `homedrive_control_requests_total{endpoint}`, `…_ring_overflows_total`,
  `…_status_batch_paths` (histogram), `…_waiters`. MQTT entities are D5's
  (desktop-mode.md §8.6) and are not changed here.
- **Failure modes.**
  - Agent hung: client timeouts of 5 s (status) and 30 s (long-poll), after which the
    extension shows "not running". Nautilus is unaffected.
  - FUSE mount hung: Nautilus's own listing hangs, as it would without the extension. The
    extension adds no I/O.
  - Agent crash leaving a dead mount: socket refused, so the extension shows "not
    running".
  - Ring overflow: resync.
  - `vfsMeta` unreadable: `cache` is `null`.
  - Drive unreachable: `/v1/status` is unaffected (no remote calls); pin answers 503
    `drive_unreachable`; `drive-link` times out.
- **Rollout and migration.** New listener, new package, nothing to migrate. Rollback means
  removing `homedrive-nautilus`. An extension older or newer than the agent sees a
  different `api` and shows "agent version not supported". The equal-version `Depends`
  makes that rare.

## 10. Impact on existing conventions (deviations to accept)

1. **Transport.** A Unix socket instead of D5's `127.0.0.1:6091` (Q1). desktop-mode.md
   §8.1, §8.6 and §10 ("HTTP 6091") would need a one-line update in D5's PR.
2. **Endpoint names** `/v1/mount`, `/v1/pin`, `/v1/unpin` replace desktop-mode.md §8.1's
   `/status`, `/pin`, `/unpin`.
3. **Tooltips.** "Disabled, with a tooltip" (issue acceptance) becomes a label plus a
   notification (Q4).
4. **Packaging.** `Recommends: python3-nautilus` on `homedrive` (issue) becomes a separate
   `homedrive-nautilus` package (Q2).
5. **Column** visible in the chooser outside the mount, empty there (Q5).
6. **Freshness for remote changes** is bounded by `poll_interval` (30 s), not "a few
   seconds". The few-seconds acceptance holds for local changes and homedrive's own
   transfers.
7. **`fs/rc` in process.** desktop-mode.md §6 already allows `fs/rc` in `internal/desktop`;
   this uses `rc.Calls.Get("vfs/queue")`. The rc HTTP server stays unused.
8. **`runtime_dir` override** hides the agent from the extension unless Nautilus has
   `HOMEDRIVE_RUNTIME_DIR` (6.2).
9. **Python in the repo.** AGENTS.md's script rules (stdlib only, `python3 -I`) apply to
   the tests and CI. The extension runs inside Nautilus's interpreter and uses only the
   stdlib plus `gi`, which nautilus-python provides.

## 11. Test strategy and confirmation

**Python** (`python3 -I -m unittest discover -s homedrive/nautilus/tests`, a new CI step;
stdlib `unittest`; one test file per concern):

- Path mapping, table-driven:
  - the mount root, a child and a deep child;
  - `HomeDrive2` beside `HomeDrive`;
  - a NAS `local_root`, and a test instance's `runtime_dir` (no match);
  - a non-`file` scheme, a non-UTF-8 path, and a mount point given with a trailing slash.
- Discovery: missing file, malformed JSON, a state-dir copy only, the
  `HOMEDRIVE_RUNTIME_DIR` override.
- Client against a fake server: `socketserver.UnixStreamServer` with
  `http.server.BaseHTTPRequestHandler` in a temp dir. Cases:
  - batching of 1,200 paths into 3 requests;
  - 413 handling;
  - timeouts leading to `agent_down`;
  - epoch change and `resync` emptying the model;
  - 409 `pin_limit` producing the refusal text;
  - `unsupported` on `api` `v2`.
- Model: the LRU caps hold at 20,001 inserts.
- **No-I/O guard:** the provider methods run against fake `NautilusFileInfo` objects while
  `socket.socket`, `open`, `os.stat`, `os.lstat` and `os.path.realpath` are patched to raise.
  The test fails if any provider method touches them.

**Go**, following AGENTS.md (table-driven `TestXxx_Case`, one `_test.go` per file, no real
rclone or Google, a fake `fs.Fs` and MemFS):

- Handlers through `httptest` and a real Unix listener in `t.TempDir()`, including:
  - a peer UID mismatch rejected (a test seam injects the UID);
  - a batch of 501 paths returns 413;
  - path validation;
  - 409 bodies with numbers;
  - long-poll wake-up, timeout, and `resync` on overflow and on a stale epoch;
  - waiter cap returning 429.
- Ring and table bounds at cap + 1.
- `CacheProbe` against a real local-backend VFS (the version-pin test of 6.7).
- Queue snapshot diffing with an injected `rc` function.
- `GuardFs` `ChangeNotify` chaining (D2).
- Run `make test`, then `orb run -m dev -- go test -race ./homedrive/...`.

**Manual checklist** (Ubuntu 26.04, Nautilus 50.2.2), with an **isolated** desktop-mode
instance only:

- Setup, following `homedrive/docs/live-testing.md`: its own token file, mount point,
  `state_dir`, `runtime_dir` and cache dir, and a scratch Drive folder as `remote`. Start
  Nautilus with `HOMEDRIVE_RUNTIME_DIR` after `nautilus -q`.
- Never point it at, stop or restart the live agent.
- Checks:
  1. Each of the seven emblems renders (none silently dropped).
  2. No menu, emblem or column value appears in `~`, in a NAS `local_root` or in `/tmp`.
  3. Pin and Unpin, with single and multiple selections; a refusal notification with
     numbers; an inherited pin shows "Pinned via".
  4. A write then close shows "Waiting to upload" within 3 s, and it clears after upload.
  5. Stop the agent: menus show the single "not running" item and the mount root gets the
     offline emblem. Restart it: emblems return without restarting Nautilus.
  6. Open a folder of 10,000 files: it scrolls without stutter and `top` shows Nautilus
     idle once filled.
  7. The column is off by default, appears in the chooser, and is empty outside the mount.
  8. "Open in Google Drive" works for a file and for a folder.

**Review questions:**

- Does any provider method, or anything it calls synchronously, do I/O?
- Does every new table name its cap in code, as a constant?
- Do the CI rclone import greps still pass, with `fs/rc` only in `internal/desktop`?

## 12. Phase ownership (sketch)

- **D5 (#180).** Unix-socket listener, discovery file, `/v1/*` with the D5 feature set,
  ChangeRing, queue snapshot, `CacheProbe`, pin store, pinner, `homedrive ctl` over the
  socket, and the one-line updates to desktop-mode.md.
- **D2 (#177).** `IssueTable`, `Inflight`, `ConflictIndex` from listings,
  `ChangeNotify` tee, `drive.reachable`. Adds those to `features`.
- **D4 (#179).** Conflict entries at creation time.
- **#153.** Extension, icons, the `homedrive-nautilus` package, Python tests, CI step,
  manual checklist results. Can start against a fake server as soon as this API is
  approved, and ships after D5.

## 13. Open questions (recommended default in bold)

1. **Q1. Transport for the control API.** **Unix socket at `<runtime_dir>/control.sock`
   with no TCP listener**. The alternative is `127.0.0.1:6091` with a mandatory token file.
2. **Q2. Packaging.** **A separate `homedrive-nautilus` package depending on
   `python3-nautilus`**. The alternative is `Recommends: python3-nautilus` on `homedrive`,
   as the issue says, which pulls Nautilus libraries onto a NAS on a default install.
3. **Q3. Read rclone's internal `vfsMeta` files for cached and partial state?** **Yes**,
   behind one adapter with a version-pinned test, falling back to `null`. If not, cut the
   cached, partial and online-only states (A3).
4. **Q4. Accept the tooltip deviation** (labels for degraded states, notifications for
   action results)? **Yes**. Nautilus 50 offers no tooltip.
5. **Q5. The column shows in Nautilus' chooser in every folder.** **Keep it, off by
   default, empty outside the mount**. The alternative is to cut the column.
6. **Q6. "Pending download" with the narrow meaning** (pinner warm-up queue or an open read
   stream)? **Yes**. The alternative is to cut the state.
7. **Q7. Command set.** **Keep Pin/Unpin, Show sync issue and Open in Google Drive; defer
   Download now and Sync now; cut Free up space and Show conflict copies**.
8. **Q8. Pinning a large folder** needs a recursive listing to apply the 80% rule.
   **Synchronous, 20 s deadline, refused with `sizing_timeout` beyond it**. The alternative,
   an asynchronous pin whose result arrives through the change feed, is more code in both
   processes.
9. **Q9. A persistent copy of the discovery file in `state_dir`**, so the empty mount
   point shows "agent not running" even before the agent has started in this session?
   **Yes**.
10. **Q10. A mount-level emblem on the mount root item**, visible from its parent folder?
    **Yes**. It is the only signal outside a menu that the agent is down.
11. **Q11. Per-pin cap.** D5 should cap the number of pinned roots so pin lookups stay
    cheap. **256**.
