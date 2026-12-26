# Design: Nautilus extension for desktop mode (issue #153)

Status: **proposed** (2026-12-02; revised the same day after review round 1), for maintainer review.

This document defines the extension and the agent-side control API that D5 (#180) must ship.

- **Architecture references:** `homedrive/PLAN.md` and `homedrive/docs/design/desktop-mode.md`
  (accepted, O1).
- **API facts** come from `homedrive/docs/research/nautilus-and-vfs-api.md` (the research note),
  and its VERIFIED, INFERRED and UNKNOWN labels are kept.
- **This document's own claims** are tagged *(verified in code)*, *(inferred)* or *(to verify)*.

## 1. The ask

Ship a Nautilus extension with the desktop-mode package. Inside the desktop mount only, it shows
each item's sync state, as emblems and an optional column, and offers Pin / Unpin. It talks only
to the running `homedrive mount` process, never to Drive. This document also fixes the control API
that the agent exposes for it.

## 2. Goals and non-goals

- **G1.** Per-item state, as emblems and an opt-in column: pending upload, pending download,
  conflict, sync issue, pinned, cached, not cached.
- **G2.** Pin and Unpin on files and folders, for single and multiple selections. A refusal under
  the 80% rule is shown with its numbers.
- **G3.** Nothing outside the mount: no menu, column value or emblem appears in a NAS-mode
  `local_root`, in a development instance's tree, or in any other folder. One exception: the
  mount-level emblem on the mount root's own entry (6.4, Q11).
- **G4.** Nautilus never blocks. Nothing on the GTK main loop makes a socket call or does file I/O
  inside the FUSE mount.
- **G5.** Mount-level state is visible: agent not running, Drive unreachable, quota, cache use.
- **G6.** Every table on both sides is bounded, and NAS mode pays nothing at runtime.

Non-goals (each would have been nice):

- "Free up space" for a single item (6.5).
- "Download now" as an action separate from Pin.
- Folder roll-ups.
- Notifications for background events.
- Any state before the agent has run once in the login session.
- Other file managers, a tray icon, a settings GUI, and NAS mode. The issue puts these out of
  scope.

## 3. What exists today

*Verified in code on `main` (138fd90):*

- **Desktop mode.** D1's `homedrive mount` mounts rclone `vfs` (`CacheModeFull`) through
  `cmd/mount2`. Since #218 (PR #226) it serves the `/v1` control API over a Unix socket,
  `<runtime_dir>/control.sock`, with no TCP listener (section 6.6 below;
  desktop-mode.md §8.1 and §8.6).
- **Configurable paths.** `mount_point` defaults to `~/HomeDrive` (#213). `runtime_dir` defaults to `$XDG_RUNTIME_DIR/home-drive`, with fallback
  `<state dir>/run`. Both can be overridden. `MkdirAll(runtime_dir, 0700)` leaves an existing
  directory's mode as it is.
- **NAS-mode server.** It binds `127.0.0.1:6090` and checks a Bearer token only when `auth_token`
  is set.
- **rclone v1.76.0:**
  - `vfs.New` takes `ChangeNotify` from `vfs.f.Features()` (`vfs/vfs.go:252-256`).
  - `tries` is incremented when an upload attempt starts (`writeback.go:350`).
  - `WriteBack.Queue()` builds and sorts the whole queue under its lock on every call
    (`writeback.go:488-516`).

D2 (#177), D4 (#179), D5 (#180) and #213 are not merged and not started.

## 4. Quality drivers

These add to desktop-mode.md's own drivers (fail fast, bounded resources, NAS mode unaffected):

1. **Responsiveness.** A 10,000-file folder in the mount opens as fast as without the extension.
   Emblems fill in within about 2 s of the agent's answer. A hung agent never freezes Nautilus.
2. **Freshness.**
   - After a write and close, "waiting to upload" appears within about 2.5 s, and clears within
     about 2.5 s of the upload ending.
   - A remote change shows within the VFS poll interval (30 s) plus about 0.5 s, and only with
     D2.
3. **Isolation.** The desktop mount, a NAS `local_root` and a test instance can share one host and
   one user, and only paths under the live desktop mount get state. Other local users can neither
   read state nor pin.
4. **Bounded idle cost.** The agent makes one in-process `VFS.Stats()` call every 2 s while a
   client is connected, and none otherwise. The extension wakes once per 25 s. Every table has a
   fixed cap (6.8).

## 5. Fit

**The feature mostly fits. It needs one increment, inside the agent's control API, and D5 owns
it.** The extension is a new client of the control API that desktop-mode.md §8.1 already plans.
The increment has two parts:

- **Transport.** A Unix socket replaces `127.0.0.1:6091` (6.6.1). Nothing needs migrating,
  because the listener does not exist yet. It does change D5's issue text (Q1).
- **Per-path state.** The agent gets bounded per-path tables and a change feed. The pin store,
  rclone's upload queue and (with D2) `GuardFs` feed them. Today the agent exposes only
  aggregates (`VFS.Stats()`).

No existing package changes for the extension itself.

**Assumption A0, on which all scoping rests.** Nautilus gives a file inside the FUSE mount a native
`file://` location, and `get_path()` returns the path under the mount point. The research note
marks this INFERRED and UNKNOWN in practice (A7; "could not establish" item 10). A0 is the first
item of the implementation spike and of the manual checklist (section 10). If it fails, scoping is
redesigned before anything else.

## 6. Proposed design

### 6.1 Overview

```
Nautilus process (GTK main loop)                   homedrive mount (desktop mode)
  HomeDriveProvider (Info/Menu/Column)                control server (internal/desktop/control)
    | dict lookups only, never I/O                     unix socket <runtime_dir>/control.sock
    v                                                   |-- GET  /v1/mount   <- Stats, quota cache, pinner, GuardFs
  Model (states, live, copies)                          |-- POST /v1/status  <- PinSet, QueueSnapshot, CacheProbe, IssueTable
    ^ GLib.timeout_add   | queue.Queue                  |-- POST /v1/pin, /v1/unpin -> pinner (D5)
  status worker  --- batched status ------------------>|
  action worker  --- pin / unpin --------------------->|
  change watcher --- long-poll ----------------------->'-- GET  /v1/changes <- ChangeRing
  reads <runtime_dir>/desktop.json once at start (never the mount)
```

### 6.2 Mount discovery and scoping

**Discovery file.** After a successful mount, the agent writes `<runtime_dir>/desktop.json`,
mode 0600, via a temporary file and a rename:

```json
{"schema":"1.0","api":"v1","socket":"/run/user/1000/home-drive/control.sock",
 "mount_point":"/home/u/HomeDrive","mount_point_resolved":"/data/home/u/HomeDrive"}
```

- `mount_point` is the cleaned absolute path from config.
- `mount_point_resolved` is `EvalSymlinks(parent) + "/" + base`. The agent computes it before
  mounting, on the parent only, which is outside FUSE. It covers a home directory reached through
  a symlink.

**Lock.** The agent holds an exclusive `flock` on `desktop.json.lock` while it runs. A second
desktop-mode instance on the same runtime dir **fails at start-up**, as it already does on the
token-file lock.

**After the agent exits.** The file stays. The extension tells live from dead by whether the
socket connects, so it can still say "agent not running".

- `$XDG_RUNTIME_DIR` is a tmpfs that is cleared at logout.
- The `<state dir>/run` fallback is on disk, so a stale file there can survive a reboot. That is
  harmless: it reads as "not running".
- If the agent has not run yet in this session, there is no file, and the extension shows
  nothing.

**Where the extension looks.** By default, in the runtime dir resolved like `Env.RuntimeDir()`:
`$XDG_RUNTIME_DIR/home-drive`, else `${XDG_STATE_HOME:-~/.local/state}/home-drive/run`.

- `HOMEDRIVE_RUNTIME_DIR` overrides this. It is a test hook: Nautilus has to be restarted with it,
  after `nautilus -q`.
- A user who overrides `runtime_dir` loses the extension unless Nautilus sees the same variable
  (Q17).

**When it reads the file.**

- The provider's `__init__` reads it once. That is a small read in the runtime dir, never in the
  mount.
- After that, only the status worker re-reads it, before each reconnect.
- Folders that were already open when `M` becomes known need a reload (F5).
- A `mount_point` of `/` or the home directory is ignored.

**Per-file check, lexical only.**

1. Require `get_uri_scheme() == "file"` (research A7; A0).
2. Take `p = get_location().get_path()` (in-memory, INFERRED, A7). If `p` is None or not valid
   UTF-8, the file is out of scope.
3. The file is in scope when, for `M` in {`mount_point`, `mount_point_resolved`}, `p == M` or
   `p.startswith(M + "/")`. Its relative path is `p[len(M)+1:]`, and `p == M` is the mount root.

No `stat`, `realpath`, `exists` or `listdir` ever runs on a path under `M`, because a hung FUSE
server would hang Nautilus. A folder reached through another symlink, or through a bind mount,
gets no state.

**Why other trees never match.** Scoping rests only on the lexical match and the discovery file:

- A NAS `local_root` such as `~/gdrive` is neither `M` nor prefixed by `M + "/"`.
- The `"/"` boundary keeps `~/HomeDrive2` out.
- A development NAS-mode instance writes no discovery file.
- A test desktop instance writes into its own `runtime_dir`, which the extension reads only
  through the test hook.
- D1's `CheckNASOverlap` is only a partial extra guard: it checks the one NAS config at
  `nas_config`, and is skipped when that file is absent (`checks_nas.go:28-35`,
  `run.go:137-143`).

The Python tests pin each of these cases (section 10).

### 6.3 The extension

**Module layout.** One module, `homedrive_nautilus.py`, of at most 500 lines.

- The pure-Python parts come first: path mapping, discovery, the Unix-socket client, the model,
  the `.old.<N>` rule and the workers.
- The provider class comes last, behind `try: import gi`, so the tests can import the module
  without Nautilus.
- If the module grows past 500 lines, the pure part moves to `/usr/share/homedrive/nautilus/` and
  is added to `sys.path`. No helper module may sit in the extension directory, because
  nautilus-python imports every `.py` file there (research A1).

**Providers** (research A2, A4, A5).

- **`update_file_info(file)`** uses the plain form and **always returns `None` (COMPLETE)
  synchronously**. It never returns IN_PROGRESS and never uses `update_file_info_full`.
  - That avoids the stall from Nautilus allowing one IN_PROGRESS request per directory (A2), and
    the unresolved argument order of `update_complete_invoke`.
  - It answers from the model, as Nextcloud's `syncstate.py` does (A9). On a miss it enqueues the
    path and answers with nothing.
- **`get_file_items` / `get_background_items`** read only the model, at one dict lookup per
  selected file. They run on many events (A5), and never enqueue a path that is already in
  flight.
- **`get_columns()`** returns one column, `homedrive_status` ("HomeDrive"), filled through
  `add_string_attribute`.

**Model** (main loop only):

| Name | Content | Cap |
|---|---|---|
| `states` | LRU `OrderedDict` path → `(flags, issue, fetched_at)`. `flags` is one small int (pin 2 bits, cache 2, transfer 2, retrying 1). `issue` is `None` or `(code, tries, message)`. Emblems and text are recomputed, not stored. | **20,000**, ≈ 2-3 MB *(inferred, ≈ 120 B each)* |
| `live` | path → the `NautilusFileInfo` objects Nautilus asked about, kept for invalidation. An evicted file only loses its automatic refresh. | **5,000** LRU. 20,000 only if weak references to PyGObject wrappers work *(to verify)* |
| `copies` | `(dir, base_name)` → set of copy names (≤ 16) | **5,000** keys, LRU |
| `inflight` | paths queued or in a request (dedup) | the queue (5,000) plus one batch |

**Conflict state is derived client-side.** The `.old.<N>` rule of `internal/oldsuffix` (`IsOld`,
`Base`) is ported to Python. Go and Python run one shared case table,
`internal/oldsuffix/testdata/cases.json`.

- **Copies.** A name `X` with `IsOld(X)` records `(dir, Base(X)) -> X`. `X` shows as a **copy**
  only when its base path is in `live` or `states`, that is, when Nautilus has shown the base in
  that folder. This mirrors `NextOldN`, where a suffix means "copy" only when the base exists.
- **Bases.** A base shows **in conflict** when `copies` holds a copy for it.
- **Order.** Whichever of the two arrives second invalidates the other, if it is in `live`.

Limits:

- Only siblings that Nautilus has loaded are seen.
- A deleted copy is noticed only through an `item` record (with D2, from `GuardFs`'s `Remove`) or
  on reload.
- D4's copies arrive as `item` records.
- The suffix is fixed at `.old.%d`, because desktop mode has no configuration key for it. If D4
  adds one, `/v1/mount` must carry it.

**Threads.** Three daemon threads, none touching GTK, each owning its own Unix-socket connection:

| Thread | Does | Timeout | A timeout means |
|---|---|---|---|
| Status worker | batched `POST /v1/status` (6.6.3); `GET /v1/mount` on a `mount` record | 5 s | **only this connection decides `agent_down`**: two timeouts in a row, or a refused connection |
| Action worker | pin and unpin; starts `notify-send` and reaps it with `Popen.poll()` every loop (≤ 4 outstanding, extras dropped and logged) | 25 s (the server's 20 s + 5 s) | "pin failed: agent did not answer"; **never** counts toward `agent_down` |
| Change watcher | the long-poll (6.6.4) | `wait` + 5 s | reconnect |

**Queueing and results.**

- Paths are enqueued only while connected. The queue is capped at **5,000**, dropping the oldest.
  A dropped path also leaves `inflight`, so a later `update_file_info` re-enqueues it.
- Results return through a main-loop `GLib.timeout_add` that drains a result queue every 250 ms.
  Verified on Nautilus 50.2.2 (#236): the main thread holds the GIL while it idles in C, so
  `GLib.idle_add` from a worker (research A6) left the workers stalled; the timer tick is what
  gives them the GIL.
- Each callback applies at most 200 results, and invalidates only files whose displayed state
  changed.

**Lost updates.** A change record can arrive for a path whose request is still in flight. The path
is then marked dirty: when its answer lands, the answer is applied and the path is enqueued once
more.

**Agent lifecycle.**

- **On connect,** `GET /v1/mount` gives `epoch` and `seq`, and the watcher starts at
  `since = seq`.
- **When the agent goes down:**
  - the extension clears `states` and invalidates live files in chunks of 200;
  - only the mount root's offline emblem remains, and the menus show the down label (6.4);
  - reconnects back off 1, 2, 4 … 30 s, re-reading the discovery file first.
- **A new `epoch`** resets the cursor and re-requests live files in batches.
- **Any `api` other than `v1`** gives `unsupported`.

### 6.4 Presentation and degraded states

An item shows at most two emblems, one per group:

| Group | State (first match wins) | Emblem keyword (icon `emblem-<kw>`) | Column text |
|---|---|---|---|
| Activity | sync issue | `homedrive-issue` | "Sync issue: <reason>" / "Upload retrying (try N)" |
| | conflict (base with copies, or a copy) | `homedrive-conflict` | "Conflict (2 older copies)" / "Conflict copy" |
| | uploading or waiting to upload | `homedrive-upload` | "Uploading" / "Waiting to upload" |
| | waiting to download (pinner queue) | `homedrive-download` | "Waiting to download" |
| Residency | pinned (self or inherited) | `homedrive-pinned` | "Pinned" / "Pinned (via folder)" |
| | fully cached | `homedrive-cached` (blue check box, #238) | "Available offline" |
| | partly / not cached / unknown | none | "Partly cached" / "Online only" / "" |
| Mount root entry only | agent down or Drive unreachable | `homedrive-offline` | none |

"Not cached" is the normal state of an on-demand mount, so it gets no emblem.

**The mount root entry.** This is the item where `p == M`, seen in its parent folder. It gets only
the mount-level emblem, with no menu and no column value. This deviates from G3 and from the
issue's "no emblem anywhere else" (Q11). Inside `M`, the folder background menu is in scope as
usual.

**Icons.**

- homedrive ships seven SVGs, `emblem-homedrive-{issue,conflict,upload,download,pinned,cached,
  offline}`, in the hicolor theme (6.10). Yaru and Adwaita have no "pinned" or "conflict" emblem
  (research A3).
- The freedesktop spec requires a fallback to hicolor. Research verified
  `Inherits=Yaru,Humanity,hicolor` for the active theme Yaru-prussiangreen only, not for Yaru
  itself.
- Nautilus drops an emblem whose icon is missing, and only logs a `g_warning` (A3). The checklist
  therefore checks every icon.
- Whether GTK 4 searches `~/.local/share/icons` is UNKNOWN (A3).

**Column.** `get_columns` takes no folder, so the column appears in the chooser of every folder
(research A4). It is **off by default**, and empty outside the mount (Q5).

**Menus.** One "HomeDrive" submenu (submenus VERIFIED, research A5) on items, and on the folder
background, inside `M`:

- `Keep offline (pin)` shows if any selected item is unpinned, and `Remove offline pin` if any is
  pinned itself. An inherited pin shows an insensitive `Pinned via "<folder>"` instead.
- An insensitive `Sync issue: <reason>` (at most 60 characters) is followed by `Show sync issue
  details`, which sends a notification.
- An insensitive `Last pin refused: <reason>` stays for 60 s after a refusal, **whether or not
  `notify-send` worked**.
- The background menu adds insensitive lines from `/v1/mount`, such as "Cache 120 of 256 GiB,
  pinned 40 GiB", "Drive 1.2 of 2 TiB used" and "3 uploads waiting".
- The pin item turns into an insensitive `Keep offline (select at most 100 items)` when more than
  100 items are selected.
- It turns into an insensitive `Keep offline (pin space full: 205 of 205 GiB)` when the mount
  document's `pinned_bytes` ≥ `pin_limit_bytes`.
- Labels built from Drive names double their underscores, so none becomes a mnemonic, and are cut
  at 60 characters. Notification bodies go through `GLib.markup_escape_text`.

**Degraded states: a deviation from the issue (Q4).** The issue asks for "disabled, with a
tooltip". Nautilus 50 never shows a menu item's `tip`: the property is deprecated as having no
effect, and the files view reads only `label`, `menu`, `name` and `sensitive` (research A5,
VERIFIED). The design uses these instead:

- **Agent not running or unsupported:** the submenu is a single insensitive item, `HomeDrive: agent
  not running` (or `… agent version not supported`).
- **State not yet known:** `HomeDrive: loading…`. Menus are rebuilt on later events (A5), so the
  next right-click is probably complete *(inferred)*.
- **Action results:** a `notify-send` notification (argument list, no shell), backed by the `Last
  pin refused` line, because whether `notify-send` works from inside Nautilus is UNKNOWN (A8).
  `send_notification` is not used, because Nautilus' application ID is UNKNOWN (A8).

Example refusal: `Not pinned: "Photos" needs 180 GiB. Pinned items would use 230 GiB, above the pin
limit of 205 GiB (80% of the 256 GiB cache).`

### 6.5 Command set

| Command | Decision | Reason |
|---|---|---|
| Pin / Unpin | **Keep** | The one per-item setting in scope. |
| Show sync issue | **Keep** | The status already carries the message, so no new endpoint is needed. |
| Open in Google Drive | **Defer** (Q9) | The ID comes from `File.DirEntry()` + `fs.IDer`, but reaching the `File` takes `VFS.Stat`, which re-lists stale parents (research B6). It needs its own bounded endpoint. Useful, but not needed first. |
| Download now | **Defer** | In CacheModeFull it means reading the whole file through the VFS (B4). Without a pin, LRU evicts it again, so Pin is the lasting form. |
| Sync now | **Defer** | Its useful form is "retry this upload now" via `vfs/queue-set-expiry` (`vfs/rc.go:516`). Without it, a failed upload waits for rclone's own backoff of up to 5 min (trial finding, desktop-mode.md §3.2-3.3): a delay, not a loss. "Upload retrying (try N)" tells the user. Revisit once D2's reasons show the need. |
| Free up space | **Cut** (Q8) | **No user-triggered eviction exists.** `Cache.Remove` is unexported and cancels a dirty upload (B3). `VFS.Remove` and `File.Remove` delete on Drive. Deleting cache files behind the VFS races its in-memory item. Unpinning does **not** free space soon either: `max_age` 0 maps to 100 years (desktop-mode.md §8.3), so files leave only under size pressure. Revisit if rclone exports `RemoveNotInUse` or the O2 keep-set lands. |
| Show conflict copies | **Cut** | The copies are siblings in the same folder, and the column already says "Conflict (2 older copies)". |

### 6.6 Agent control API v1 (D5's contract)

#### 6.6.1 Transport and security

**Recommendation (Q1): HTTP/1.1 over a Unix stream socket at `<runtime_dir>/control.sock`, with
no TCP listener.**

**Access checks.**

- At start-up, the agent checks that `runtime_dir` is owned by its UID with `mode & 0077 == 0`,
  and refuses to start otherwise.
- After `Listen`, it `chmod`s the socket to 0600.
- `SO_PEERCRED` is the check that enforces access: connections from another UID are closed.

**Why not loopback TCP.**

- `127.0.0.1:6091` can be reached by every local user and by web pages in the user's browser. A
  no-CORS `POST` with a `text/plain` body is a "simple" request, so a page could pin a folder
  *(inferred from standard browser behaviour)*.
- `homedrive/docs/live-testing.md:16` suggests 6091 as an example free port for test instances, so
  port collisions are likely on a development host.

**Cost.**

- In Python, the client is `http.client.HTTPConnection` with `connect()` overridden for
  `AF_UNIX`: about 10 lines of stdlib.
- In Go, it is `net.Listen("unix", path)`, served the way `internal/http.Server.Serve(ln)`
  already is. `curl --unix-socket` works for debugging.
- A stale socket is unlinked only after the token and discovery locks are held. A socket path
  over 107 bytes fails start-up.
- TCP `/metrics` scraping is lost (Q1). MQTT carries the desktop entities anyway (desktop-mode.md
  §8.6).
- If TCP is kept (section 7, A1), only the transport and an `Authorization` header change.

**Conventions.**

- **Errors.** Bodies are JSON, and errors extend the NAS shape:
  `{"error": "<text>", "code": "<code>"}`.
- **Schema rules,** from status-v2.md §5.3: RFC3339 UTC timestamps with `Z`, to the second;
  `null` for absent values, never `""`; additive changes bump the minor version, breaking changes
  the major.
- **Paths.** Relative to the mount, `/`-separated UTF-8, with no leading `/`, no `.` or `..`, and
  at most 4,096 bytes; `""` is the root. Responses may carry paths because the channel is private
  (MQTT, by contrast, carries codes only).
- **Versioning.** The `/v1` prefix is **this design's choice**, not the maintainer's. It renames
  desktop-mode.md §8.1's `/status`, `/pin` and `/unpin` (Q15).

#### 6.6.2 Endpoints

| Method, path | Request | 200 response | Other statuses | Limits |
|---|---|---|---|---|
| `GET /v1/mount` | none | mount document | 503 `starting` | none |
| `POST /v1/status` | `{"paths":[...]}` | `{"epoch","seq","items":[...]}` in request order | 400 `bad_request`; 413 `batch_too_large` (more than 500 paths) or `body_too_large` (body over 1 MiB) | 500 paths; body ≤ 1 MiB; 2 s deadline for cache reads |
| `GET /v1/pins` | none | `{"pins":[{"path","bytes"}],"pinned_bytes","pin_limit_bytes"}` | none | pinned roots sorted by path; sizes as recorded at pin time (#326) |
| `POST /v1/pin` | `{"paths":[...]}` | `{"pinned":[...],"pinned_bytes","pin_limit_bytes"}` | 409 `pin_limit`; 404 `not_found`; 503 `sizing_timeout` / `drive_unreachable` | 100 paths; all or nothing; 20 s deadline |
| `POST /v1/unpin` | `{"paths":[...]}` | `{"unpinned":[...],"pinned_bytes"}` | 409 `pinned_by_ancestor` (+`ancestor`); 404 `not_pinned` | 100 paths; all or nothing |
| `GET /v1/changes?epoch=E&since=N&wait=25` | none | `{"epoch","seq","resync":bool,"changes":[{"seq","path","kind"}]}` | 400 `bad_request`; 429 `too_many_waiters` | `wait` ≤ 25 s; 8 waiters; 512 records |
| `GET /healthz`, `GET /metrics` | as in NAS mode | | | |

**Pin rules (D5).** Pinning a folder that contains pinned items **absorbs** them: the inner pins
are removed, and the 80% check counts the folder's bytes once. Pinning inside a pinned folder is a
no-op success, reported as pinned through the ancestor.

**Mount document** (`schema` "1.0"):

```json
{"schema":"1.0","api":"v1","epoch":"4f1c9a2e","seq":1042,"ts":"2026-12-02T09:00:00Z",
 "version":"0.3.0","state":"mounted","mount_point":"/home/u/HomeDrive",
 "features":["pin","cache","upload","upload_retrying","download_queued"],
 "drive":{"reachable":null,"last_ok":null,"last_error":null},
 "quota":{"used_bytes":1288490188800,"total_bytes":2199023255552,"refreshed_at":"2026-12-02T08:55:00Z"},
 "cache":{"used_bytes":128849018880,"cap_bytes":274877906944,"files":5123,"out_of_space":false,
          "pinned_bytes":42949672960,"pin_limit_bytes":219902325555},
 "uploads":{"queued":3,"in_progress":1,"retrying":0}}
```

- **`features`** names, per state, what this build can compute. D5 provides `pin`, `cache`,
  `upload`, `upload_retrying` and `download_queued`. D2 adds `transfer_errors`, `remote_changes`
  and `drive_reachable`. The extension draws nothing for a state that is not listed.
- **`state`** is one of `starting`, `mounted` or `stopping`.
- **`drive`** is the breaker's view of Drive (desktop-guardfs.md 5.3). `reachable` is `null` until
  the first remote call completes, then `true` or `false`. `last_ok` and `last_error` are RFC 3339
  UTC timestamps of the last reachable-class and unreachable-class result, `null` until one happens.
  `last_error` is a time, not a message (D2 defaults, #241). A change of `reachable` writes a
  `mount` record to the feed. Meaningful only when `features` lists `drive_reachable`; without it the block is all `null`.
- **`seq`** is the feed position when the document was built.
- **`quota`** is `null` until the first refresh. It is refreshed at most every 5 min and never
  fetched live per request (the status-v2 rule).
- **`pin_limit_bytes`** is `floor(0.8 × cap_bytes)`. desktop-mode.md §8.2 says "say, 80%" and the
  issue fixes 80%; the `floor` rounding is this design's.

**Status item:**

```json
{"path":"Docs/report.odt","pin":"inherited","pin_root":"Docs","cache":"partial",
 "transfer":"upload_queued",
 "issue":{"code":"upload_retrying","op":"upload","since":null,"tries":3,"message":null}}
```

| Field | Values | `null` means |
|---|---|---|
| `pin` | `self`, `inherited` | not pinned |
| `pin_root` | the pinned ancestor when `inherited` | not inherited |
| `cache` | `full`, `partial`, `none` | unknown: feature absent, metadata unreadable or torn, a name that may encode differently, a directory, or the deadline passed |
| `transfer` | `uploading`, `upload_queued`, `download_queued` | nothing in flight |
| `issue` | `{code, op, since, tries, message}`. `code` is `upload_retrying` (D5), or `upload_failed`, `download_failed`, `conflict_unresolved`, `refused` (D2/D4). `message` ≤ 256 B or `null`. | no issue known |
| `error` | `invalid_path` (other fields absent) | |

`pin: "inherited"` (or `"self"`) with `cache: "none"` means the file is **pending**: it is
inside a pinned folder, and the pinner has not downloaded it yet. That is the normal state of
a file just added to a pinned folder, on Drive or through the mount, until the pinner queues
it (`transfer: "download_queued"`) and reads it, a few seconds later. A client should show it
as "waiting to be pinned", not as a fault. A file that stays in that state for minutes with
nothing queued is a fault, to be looked for in the agent log.

There is no `type` field. The extension uses `file.is_directory()` (in-memory, *inferred*), and the
agent never stats a path for this call.

#### 6.6.3 Bounding the calls

**`/v1/status`.**

- It reads `seq` **before** it builds any item, which is the server half of the lost-update rule.
- It reads in-memory tables only, plus one metadata read per path for `cache` (6.7). It never
  calls `VFS.Stat` and never lists Drive.
- After the 2 s deadline, the remaining items keep every in-memory field and get `cache: null`.
  The deadline never produces a 503.

**Client batches** hold at most 500 paths **and** 768 KiB of body, and are sent 50 ms after their
first path. On a 413 the client halves the batch and retries.

**`/v1/pin`** sizes the folder, which may need listings. After 20 s it returns 503
`sizing_timeout` and pins nothing (Q10).

#### 6.6.4 Change delivery: long-poll

**Decision: long-poll on a bounded ring, with an epoch and sequence numbers.**

`ChangeRing` keeps the last **1,024 records or 256 KiB of paths**, whichever comes first. Each
record is `{seq, path, kind}`, and `seq` grows by 1 within an epoch.

| Kind | Meaning | Emitted |
|---|---|---|
| `item` | `path` may have changed; refetch it | on any per-path change |
| `subtree` | everything under `path` may have changed | on a pin or unpin of a folder, or a collapsed burst |
| `cache` | residency may have changed anywhere; refetch live items | when `diskCache.files` or `bytesUsed` drops between ticks, the only sign of an eviction (research B2-B3); at most once per 10 s |
| `mount` | refetch `/v1/mount` | at once for `state`, `drive.reachable` and upload counts; at most once per 10 s for cache bytes or quota |

**Coalescing.** A 250 ms window drops duplicate `(path, kind)` records. More than **64** records
under one directory in that window collapse into a single `subtree` record.

**Answering a poll.**

- A request returns at once when records newer than `since` exist; otherwise it returns an empty
  list after `wait`.
- It answers `"resync": true`, with no records, when `epoch` differs (an agent restart) or `since`
  is older than the oldest kept record (an overflow). The client then drops `states` and
  refetches its live items. After a restart, it takes the cursor from `/v1/mount`.
- The client spaces resyncs and `cache` refetches at least 10 s apart.

**Why long-poll.**

- Plain polling every 2 s costs 43,200 requests a day per client, and needs whole-snapshot diffs
  after an overflow.
- Long-poll needs only one JSON document per response, a plain `http.client` timeout, a condition
  variable and a deadline in Go, and an explicit `resync`.
- Server-sent events would match long-poll's latency, but would add stream parsing, keep-alives
  and a watchdog on both sides, for a single client.

**Activity ticker** (this replaces any fixed refresh).

- **When it runs.** It ticks every 2 s, but only while a long-poll waiter exists or a
  `/v1/status` request came in during the last 60 s.
- **What a tick does.** Each tick makes one `VFS.Stats()` call. That supplies the aggregates and
  the `cache` and `mount` triggers. If uploads are queued or in progress, or the last snapshot was
  not empty, the tick also takes a `vfs/queue` snapshot and diffs it into `item` records.
- **Backoff.** While the queue holds more than 10,000 entries, the snapshot backs off to every
  10 s, because rclone builds and sorts the whole queue on every call.
- **Latency.** For local changes, the ticker bounds driver 2: a 2 s tick, 250 ms of coalescing, a
  50 ms batch and one idle callback come to about 2.5 s.

### 6.7 Where each state comes from

| State | Source in the agent | Phase | Bound | Freshness |
|---|---|---|---|---|
| pinned / inherited | D5 pin store (Bolt); in memory, the set of pinned roots; lookup walks the ancestors (depth ≤ 64) | D5 | ≤ 256 roots (Q18) | immediate (`subtree`) |
| pin numbers | pinner: pinned bytes from listings (desktop-mode.md §8.2); cap from config | D5 | scalars | `mount` record |
| `upload_queued` / `uploading` | `rc.Calls.Get("vfs/queue").Fn`, in process, on the ticker (research B0; `fs/rc` is allowed in `internal/desktop`) | D5 | snapshot ≤ **10,000**; beyond that, `transfer` is `null` for missing paths, while `/v1/mount` counts stay exact | ≈ 2.5 s. A file open for writing is not queued until closed (B1). |
| `upload_retrying` | the same snapshot: `tries ≥ 1 && !uploading`. `tries` counts started attempts (`writeback.go:350`), and a successful upload leaves the queue. | D5 | same | ≈ 2.5 s |
| `upload_failed` / `download_failed` with message | `GuardFs` records each failed `Put`/`Update`/`Open` per path, and clears it on that path's next success. rclone keeps no error text (B7). | D2 | `IssueTable` LRU **1,000**, 256 B messages | immediate (`item`) |
| `download_queued` | the pinner's warm-up queue only. The VFS has no download queue (B4). | D5 | the pinner's queue | on enqueue and dequeue |
| conflict | **not in the agent**: derived by the extension (6.3). D4's copies, and deletions seen by D2, arrive as `item` records. | client | client `copies` | as Nautilus loads the folder |
| `cache` | `CacheProbe` (below) | D5 | no table; ≤ 64 KiB read per path | as of rclone's last save; rclone writes the ranges when it closes the cache item, about 5 s after the last handle closes, so `cache` lags for an open or just-closed file |
| remote changes | `GuardFs.Features()` chains `ChangeNotify`: it records `(path, EntryType)` as an `item` record, then calls the VFS callback unchanged. The hook point is verified (`vfs/vfs.go:252-256`); that the chain works end to end is *to verify* in D2. | D2 | the ring | poll interval (30 s) + ≈ 0.5 s; **none without D2** |
| `drive.reachable` | the outcome of `GuardFs`'s last remote call | D2 | scalars | immediate (`mount`) |

**`CacheProbe` and rclone's internal `vfsMeta` format.** The format's stability is UNKNOWN
(research B1-B2).

- **What it reads.** `CacheProbe` reads `<diskCache.pathMeta>/<OS-encoded path>`, where
  `pathMeta` comes from `VFS.Stats()`. The file holds JSON `Info{ModTime, ATime, Size, Rs,
  Fingerprint, Dirty}` (`vfs/vfscache/item.go:76-84`).
- **Mapping.** No file means `none`. If `Rs` covers `[0, Size)` the state is `full`; otherwise it
  is `partial`. The file is opened with `O_NOFOLLOW|O_NONBLOCK`.
- **Name encoding.** rclone maps names with `encoder.OS.FromStandardPath`
  (`vfs/vfscache/cache.go:236, 262-270`), which homedrive does not import. A path that the
  encoding might change answers `null`: control characters, invalid UTF-8, or a `.` or `..`
  segment *(inferred)*. Adding `lib/encoder` to the allow-list instead is Q3.
- **Torn reads.** `_save` truncates and rewrites in place (`os.Create`, `item.go:213-227`), so a
  reader can see an empty or partial file. An empty or unparsable file gives `null`.
- **Version pinning.** A test pins this behaviour to the rclone version in `go.mod` (section 10),
  so a bump that changes the format fails CI rather than drawing wrong emblems.

### 6.8 Resource budget

**Agent (desktop mode only).** Everything lives in `internal/desktop` and its subpackage `control`,
which only `homedrive mount` starts. NAS mode creates none of it at runtime. It does link a few
tens of KiB more code *(inferred)*; the PR gives the arm64 figure (AGENTS.md).

| Table | Cap | Worst-case memory *(inferred)* |
|---|---|---|
| ChangeRing | 1,024 records / 256 KiB | ≈ 300 KiB |
| IssueTable | 1,000 paths, 256 B messages | ≈ 400 KiB |
| Upload queue snapshot | 10,000 entries | ≈ 2 MiB, plus rclone's copy during a call |
| Long-poll waiters | 8 | 8 goroutines |

In total that is under ≈ 3 MiB worst case, and a few KiB when idle. CPU cost is one `Stats()` call
every 2 s while a client is connected, and none otherwise, which is near zero even on a Pi-class
arm64 board.

**Nautilus.**

- `states` takes ≈ 2-3 MB, plus `live` and `copies` at 5,000 entries each. The three threads are
  idle in blocking reads.
- A 10,000-file folder costs 10,000 `update_file_info` calls of a few µs each, and about 20
  `POST /v1/status` calls over 1-2 s.
  - On the agent, that means 10,000 metadata `open()`s (mostly ENOENT) and about 150 B of response
    per item.
  - At most 5,000 invalidations follow, in chunks of 200.
- At rest, the extension runs one long-poll per 25 s.

### 6.9 Dependencies on unmerged work

- **#180 (D5) is required.** It brings the listener, the discovery file and lock, `/v1/*`, the
  ring and ticker, the pin store, the pinner and the 80% rule. Without it the extension can only
  say "agent not running".
- **#213 is not needed.** The mount point comes from the discovery file.
- **#177 (D2) is optional.** It adds sync-issue reasons, deletion and remote-change records, and
  `drive.reachable`.
- **#179 (D4) is optional.** It makes its copies appear at once instead of at the next folder
  load.

| Merged | `features` | The extension shows |
|---|---|---|
| D5 only | `pin`, `cache`, `upload`, `upload_retrying`, `download_queued` | pinned; cached / partial / online only; uploads; "Upload retrying (try N)" without a reason; waiting to download; conflicts from sibling names; quota and cache in the background menu |
| + D2 | adds `transfer_errors`, `remote_changes`, `drive_reachable` | sync issues with reasons; remote edits within the poll interval; "Drive unreachable" |
| + D4 | same | conflicts created by this agent show at once |

With D5 alone, #153's acceptance is met except for sync issues with a reason and remote freshness.
Sequencing is Q12; the scope added to D2 is Q13, and to D5 is Q14. D4 only emits `item` records
for the copies it creates. #153 itself owns the extension, the icons, the `homedrive-nautilus`
package, the shared `cases.json`, the Python tests and their CI step, and the spike and checklist.

### 6.10 Packaging

**Recommendation (Q2): a second, small package, `homedrive-nautilus`.**

- **Build.** It is a second `nfpms` entry in the same goreleaser config, with no binary. Whether
  goreleaser builds that is *to verify*.
- **Dependencies.** `Depends: homedrive (= <same version>), python3-nautilus` and
  `Recommends: libnotify-bin`.
- **Extension file.** `homedrive_nautilus.py` goes to `/usr/share/nautilus-python/extensions/`
  (research A1, VERIFIED from `nautilus-python.pc`).
- **Icons.** They go to `/usr/share/icons/hicolor/scalable/emblems/`. Whether Ubuntu's hicolor
  `index.theme` lists that directory is *to verify*; the fallback is `scalable/status`. The dpkg
  icon-cache trigger is *(inferred)*.

**Why not `Recommends: python3-nautilus` on `homedrive`,** as the issue words it? apt installs
Recommends by default, and `python3-nautilus` depends on `libnautilus-extension4` and
`gir1.2-nautilus-4.1` (A1). A headless Pi NAS would then pull in Nautilus and GTK.

**After install.**

- **`postinst`** prints `Restart Files to load the HomeDrive extension: nautilus -q`. Nautilus
  cannot reload extensions (A1), and postinst runs as root, so it must not kill user processes.
- **A user install** puts the extension in `~/.local/share/nautilus-python/extensions/` (A1).
  Whether icons in `~/.local/share/icons` work is UNKNOWN (A3), so the docs also name
  `~/.icons/hicolor/` *(to verify)*.

## 7. Alternatives considered

- **A1. Loopback TCP `127.0.0.1:6091` with a token file** (D5's issue text).
  - *Strongest form:* one transport; `curl` and Prometheus work unchanged; a 0600 token in a 0700
    dir gives per-user access.
  - *Why it loses:* every request then needs the token, or other users and browser pages reach a
    server that changes state. The token also adds a lifecycle (create, rotate, a start-up race).
    The socket gives the same control with less code and no port collision.
- **A2. A D-Bus session service.**
  - *Strongest form:* GNOME-native and access-controlled per user, with signals and async proxies
    that fit the main loop.
  - *Why it loses:* it needs a new Go D-Bus dependency, and it drops the HTTP surface that
    `homedrive ctl`, `curl` and the Go tests use.
- **A3. Cut the cached, partial and not-cached states** instead of reading `vfsMeta`.
  - *Strongest form:* no dependency on an internal format.
  - *Why it loses:* "will this open offline?" is the main question on an on-demand mount, and the
    issue asks for it. This is the fallback if Q3 is answered "no".
- **A4. IN_PROGRESS async `update_file_info`.**
  - *Strongest form:* it saves the invalidate round trip.
  - *Why it loses:* Nautilus allows one request per directory at a time, so a large folder costs
    10,000 sequential round trips. A lost reply stalls the folder, with no timeout found (research
    A2), and the argument order of `update_complete_invoke` is unresolved.
- **A5. `homedrive ctl pin` plus Nautilus scripts.** It loses because scripts appear in every
  folder (fails G3) and show no state (fails G1).

**Cut in review round 1.** Each can be restored without changing the rest:

- **C1.** An agent-side `ConflictIndex` built from `GuardFs` listings. It would see unloaded
  siblings, at a cost of ≈ 3 MiB and a dependency on D2.
- **C2.** Folder roll-ups (`below.uploads`, `below.issues`).
- **C3.** A `downloading` state, from a `GuardFs` table of open read streams.
- **C4.** A `state_dir` copy of the discovery file, for "agent not running" before the agent's
  first start in a session.
- **C6.** "Open in Google Drive" through a bounded `/v1/drive-link` (Q9).

## 8. Consequences

**Better:** state without a terminal; one API also serving `homedrive ctl`; no cross-user or browser
surface. **Worse:** Python inside Nautilus (mitigated by the no-I/O rule); rclone `vfsMeta` dependency;
two packages; a global column; loaded-sibling conflicts only. **Harder to change:** `/v1` names,
`features` tokens, and the discovery file's location and schema (pinned by equal-version `Depends`).

## 9. Cross-cutting concerns

**Security.** Access control is in 6.6.1, and escaping and `O_NOFOLLOW|O_NONBLOCK` in 6.4 and 6.7.
In addition, every request is validated (path rules, batch caps, a 1 MiB body limit, and
`ReadHeaderTimeout` as in `internal/http`). Pin and unpin are the only mutations. No endpoint
deletes, evicts or writes user data.

**Privacy.**

- Paths cross only the private socket, and `issue.message` is at most 256 B.
- Neither side logs file contents.
- The agent logs paths only at DEBUG.
- The extension logs only connection changes, unless `HOMEDRIVE_NAUTILUS_DEBUG=1` is set.
- No new data goes to Google, so `docs/legal/` is unaffected.

**Observability.** Logs are slog JSON with `op=control`. `/metrics` gains request, ring-overflow
and waiter counters. The MQTT entities stay D5's (desktop-mode.md §8.6).

**Failure modes.**

- **Agent hung, pin hangs, agent down, version skew:** see the thread table and agent lifecycle
  in 6.3.
- **Drive unreachable:** see the endpoint table in 6.6.2.
- **Ring overflow:** see 6.6.4.
- **Torn `vfsMeta`:** see 6.7.
- **Hung FUSE mount:** only Nautilus's own listing hangs; the extension adds no I/O to it.
- **Agent crash leaving a dead mount:** the socket refuses connections, so the extension shows
  "not running".

**Rollout.** A new listener and a new package, with nothing to migrate. Rollback means removing
`homedrive-nautilus`.

## 10. Test strategy and confirmation

**Spike first** (Ubuntu 26.04, Nautilus 50.2.2):

1. Confirm A0: a file in a FUSE mount under `$HOME` has the `file` scheme and its path under the
   mount.
2. Check that `GLib.idle_add` works from a worker thread. **Done 2026-12-04: it does not** (workers starve on the GIL inside Nautilus); the extension uses the timer drain (#236).
3. Check weak references to `NautilusFileInfo`.

**No-I/O guard.** A Python test runs every provider method on fake `NautilusFileInfo` objects while
`socket.socket`, `open`, `os.stat`, `os.lstat` and `os.path.realpath` are patched to raise.

**Python tests** run with `python3 -I -m unittest discover -s homedrive/nautilus/tests` as a new CI
step, using stdlib `unittest` against a fake `socketserver.UnixStreamServer`. They cover:

- path mapping: root, the resolved alias, `HomeDrive2`, a NAS `local_root`, a test tree,
  non-`file` and non-UTF-8 paths, discovery files naming `/` or `$HOME`, missing or malformed
  files, and the env override;
- the shared `.old.<N>` `cases.json`, in either arrival order;
- batching by count and bytes, and halving on 413;
- `agent_down` from status timeouts only, never from pin timeouts;
- resync and its rate limit, the lost-update re-enqueue, and the starting cursor;
- the refusal text and the `Last pin refused` line;
- `unsupported` when the agent reports `api: v2`;
- every cap at cap + 1.

**Go tests** follow AGENTS.md (table-driven, one `_test.go` per file, no Google calls). Handler tests
run over `httptest` and a real Unix listener in `t.TempDir()`. They cover:

- peer UID, runtime-dir owner and mode, and the 0600 socket;
- 413, the deadline yielding `cache: null`, and path validation;
- 409 bodies, and pin absorption;
- long-poll wake-up and timeout, resync on overflow and on a stale epoch, the 64-record collapse,
  and 429;
- ring and table caps, the ticker stopping with no client, and the queue diff (with
  `upload_retrying`);
- `CacheProbe` against a real local-backend VFS: partial, then full, then empty and torn
  metadata. The precedent is `internal/desktop/mounter_rclone_test.go:18`, which imports
  `backend/local` in a `_test.go`, and the CI backend grep excludes tests.
- D2 adds a `ChangeNotify` chaining test.

Run `make test`, then `orb run -m dev -- go test -race ./homedrive/...`. Reviewers also check that
no provider path does I/O, that every cap is a named constant, and that the rclone import greps
pass.

**Manual checklist** (Ubuntu 26.04, Nautilus 50.2.2). Use only an **isolated** desktop-mode instance,
per `homedrive/docs/live-testing.md`. It needs its own token file, mount point, `state_dir`,
`runtime_dir` and cache dir, and a scratch Drive folder as `remote`. Start Nautilus with
`HOMEDRIVE_RUNTIME_DIR` after `nautilus -q`. Never touch the live agent.

1. A0 holds: items in the mount get state.
2. Every emblem renders.
3. No menu or column value appears in `~`, a NAS `local_root` or `/tmp`. The mount root entry
   shows only the offline emblem, and only while the agent is down.
4. Pin and Unpin work for single and multiple selections. A refusal shows its numbers, both in
   the notification and in the menu. An inherited pin shows "Pinned via".
5. A write then close shows "Waiting to upload" within about 2.5 s, and the emblem clears after
   the upload.
6. With the agent stopped there is one "not running" item. After a restart, state returns without
   restarting Nautilus.
7. A 10,000-file folder scrolls without stutter, and Nautilus is idle afterwards.
8. The column is off by default and empty outside the mount.
9. A `.old.1` sibling makes both files show conflict.

## 11. Open questions (recommended default in bold)

Questions marked *deviation* change what the issue or desktop-mode.md says. Two conventions are
extended without deviating:

- `rc.Calls.Get("vfs/queue")` runs in process through `fs/rc`, which `internal/desktop` already
  allows (desktop-mode.md §6).
- AGENTS.md's Python rules (stdlib only, `python3 -I`) apply to the tests and CI. The extension
  itself uses the stdlib plus `gi`.

1. **Q1. Transport** (*deviation* from D5's issue text). **Unix socket at
   `<runtime_dir>/control.sock`, with no TCP listener.** This gives up Prometheus scraping of
   `/metrics`. desktop-mode.md §8.1, §8.6 and §10 get one-line updates in D5's PR. The
   alternative is `127.0.0.1:6091` with a mandatory token.
2. **Q2. Packaging** (*deviation* from the issue's `Recommends: python3-nautilus` on
   `homedrive`). **A separate `homedrive-nautilus` package.**
3. **Q3. Read rclone's internal `vfsMeta` for cached and partial state?** **Yes, with a
   version-pinned test, and `null` for names that may encode differently.** The alternatives are
   adding `lib/encoder` to the allow-list, or cutting the states (A3).
4. **Q4. Labels plus notifications in place of tooltips** (*deviation* from the issue's
   acceptance)? **Yes.**
5. **Q5. The column** (*deviation*: it shows in the column chooser outside the mount). **Keep it,
   off by default and empty outside the mount**, rather than cut it.
6. **Q6. Should "pending download" mean the pinner's warm-up queue only?** **Yes**, rather than
   cutting the state.
7. **Q7. Command set.** **Keep Pin/Unpin and Show sync issue; defer Download now, Sync now and
   Open in Google Drive; cut Show conflict copies.**
8. **Q8. Cut "Free up space"?** This accepts that no user-triggered eviction exists, and that
   unpinned files leave the cache only under size pressure. **Yes**, until rclone exports a safe
   single-item eviction.
9. **Q9. Open in Google Drive** (a bounded `/v1/drive-link`: 5 s, one lookup at a time). **Defer
   it to a follow-up issue after #153.**
10. **Q10. Pinning a large folder.** **Synchronous, with a 20 s deadline and `sizing_timeout`
    beyond it.** The alternative is an async pin whose result arrives through the change feed.
11. **Q11. The mount root entry shows the mount-level emblem in its parent folder, with no menu
    and no column** (*deviation* from "no emblem anywhere else")? **Yes.**
12. **Q12. Sequencing of #153.** Either (a) #153 is blocked by #177 and #179 and keeps its full
    acceptance, or (b) #153 ships after D5 with first-release acceptance relaxed: no sync-issue
    reasons, no remote freshness. **(b).**
13. **Q13. Scope added to D2 (#177)**, whose phase text is "GuardFs + bounded timeouts":
    `IssueTable`, the `ChangeNotify` tee, `Remove` records and `drive.reachable`. **Add them to
    #177.**
14. **Q14. Scope added to D5 (#180):**
    - the socket listener and its checks;
    - the discovery file and lock;
    - the `/v1` API;
    - the ring and ticker, and the queue snapshot;
    - `CacheProbe`;
    - the pin store and pinner, with absorption;
    - `homedrive ctl` over the socket;
    - the desktop-mode.md updates.

    **Add them to #180.**
15. **Q15. A versioned API path** (this design's choice; *deviation* from desktop-mode.md §8.1),
    renaming `/status`, `/pin` and `/unpin`. **Yes.**
16. **Q16. Remote-change freshness** (*deviation* from the issue's "few seconds") relaxed to the
    poll interval (30 s), and only with D2. **Accept.**
17. **Q17. A `runtime_dir` override hides the agent from the extension** unless Nautilus has
    `HOMEDRIVE_RUNTIME_DIR` (*deviation*: a documented limitation). **Accept, and document it.**
18. **Q18. Cap on pinned roots** (D5). **256.**
