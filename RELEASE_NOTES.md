# Release notes

## homedrive v0.2.0

Adds desktop mode: your Google Drive mounted on `~/HomeDrive`, with files
fetched when you open them and kept in a local cache. NAS mode, the two-way
sync of a local folder, is unchanged apart from the fixes listed below.
Desktop mode is Linux only and Google Drive only. Built and tested as release
candidates `0.2.0-rc1` to `0.2.0-rc9` on the maintainer's desktop (Ubuntu,
GNOME) and NAS (Raspberry Pi, Debian 12).

### Desktop mode (new)

- `homedrive mount` mounts Drive through FUSE, using rclone's VFS with a
  size-capped cache in `~/.cache/home-drive` (#176). It needs a token file of
  its own; `~/.config/homedrive/desktop.yaml` is optional. See
  [desktop-mount.md](homedrive/docs/desktop-mount.md).
- The user unit `homedrive-desktop.service` runs it while you are logged in to
  a graphical session and stops it at logout. On stop it waits only for files
  not yet uploaded, then unmounts. A mount left behind by a crash is cleaned
  up at the next start (#178, #309).
- Offline, a file that is not cached fails with an I/O error within seconds
  instead of blocking for minutes. Cached files keep working and new writes
  are queued until Drive is reachable (#177).
- Conflicts follow NAS mode: newer wins, and the other version is kept as
  `<name>.old.<N>` on Drive, without `.old` chains (#179).
- Pinning ("Keep offline"): pinned files and folders stay in the cache, up to
  80% of its size. A control API on a Unix socket and `homedrive ctl desktop`
  show the mount state, pins and recent changes (#217).
- A file added to a pinned folder after the pin, locally or from Drive, is
  downloaded and kept too, and counts toward the pinned size. If a pinned
  folder grows past the limit, the agent logs a warning and unpins nothing
  (#328).
- Google Docs, Sheets, Slides, Drawings, Forms, Sites and My Maps appear as
  small link files (`<name>.gdoc.html`, `.gsheet.html`, `.gslides.html`,
  `.gdraw.html`, `.gform.html`, `.gsite.html`, `.gmap.html`, and `.glink.html`
  for other Google types). Opening one opens the document in the browser.
  Renaming, moving or deleting one renames, moves or trashes the Google file
  (#302).
- Each link-file suffix has its own MIME type, so file managers show a
  document, spreadsheet, presentation or drawing icon (#305). An optional
  script, `homedrive/scripts/google-icons.py`, downloads Google's own icons
  for one user; they are not shipped in the package.
- A move or rename into a folder listed in the last minute makes one Drive
  call instead of two: about 0.7 s per file instead of 1 to 2 s (#308).
- GNOME Files' "Move to Trash" cannot create a `.Trash-<uid>` folder at the
  root of the mount, which would land on Drive outside Drive's trash (#262).
- New package `homedrive-nautilus`: a GNOME Files extension with sync-state
  emblems, an optional HomeDrive column, and Pin and Unpin menu entries
  (#217).

### NAS mode

- Drive writes, deletes and pushes through a symlinked folder inside
  `local_root` are refused and logged as an ERROR (#166).
- The pull skips Google-native files (Docs, Sheets, Slides, Drawings...).
  Before, each change to one logged an ERROR "object not found", because
  they have no content to download. Push and the hourly bisync already
  skipped them (#321).
- A Google Doc and a real `.docx` with the same name in the same folder no
  longer make the hourly bisync pull the file and push it back every hour.
  rclone lists a Doc under its export name, so the two collided. The bisync
  listing now skips Google-native files (#325).
- Looking a path up on Drive (to check, download, move, delete or update a
  file) never resolves to a Google-native file any more. Before, deleting the
  local `X.docx` could trash the Google Doc `X` on Drive, and a real file
  sharing its name with a Doc could not be updated. When both exist, the real
  file is used (#331).

### Packaging

- Installing, upgrading or downgrading the `homedrive` package restarts the
  running services: the NAS units `homedrive@<user>.service` and, for each
  logged-in user, `homedrive-desktop.service`. A stopped or disabled unit
  stays stopped (#304).
- Supported platforms: Debian 12 and Ubuntu 24.04 or later.

### Known limits

- A move or rename in the mount still waits for Drive. Moves that return at
  once are planned (#310).
- Two rare cases can upload stale content or lose an edit in desktop mode:
  another program keeping a file open while an editor saves it atomically
  (#293, in rclone's VFS cache), and a file still open for writing when the
  mount stops (#314).
- Google-native documents are still not copied to the NAS, only skipped.
  Use desktop mode to open them.
- On the NAS, a Word or PowerPoint copy of a Google Doc downloaded by an
  earlier release and edited locally since is kept, and its upload is skipped
  at every bisync: Drive refuses to overwrite a Google Doc with it. Rename it
  to keep it as a real file.
- `pins:` in the configuration file and MQTT/Home Assistant for the desktop
  agent are not in this release (#180).

### Upgrade path

NAS mode: drop-in replacement for v0.1.2. No configuration, schema or MQTT
changes; the package restarts `homedrive@<user>.service` itself.

Earlier releases' hourly bisync downloaded Google Docs to the NAS as Word or
PowerPoint copies (`.docx`, `.pptx`). This release no longer treats those as
Drive files, so its first bisync plans to remove them from the NAS. If there
are more than 50, the mass-deletion guard blocks the run and logs a WARN.
Check the listed paths, then run `homedrive ctl allow-deletes` and
`homedrive ctl resync` once. The copies go to the local trash
(`.Trash-<uid>` in `local_root`); the Google Docs on Drive are not touched.
The block is held in memory, so after a restart wait for the next bisync (or
run `homedrive ctl resync`) before allowing it.

Desktop mode is opt-in. Create the token file, then
`systemctl --user enable --now homedrive-desktop.service` (see
[desktop-mount.md](homedrive/docs/desktop-mount.md)). If you used the interim
`rclone mount` unit, follow "Switching from the D0 `rclone mount` unit" in the
same document.

## homedrive v0.1.2

Fixes for the NAS sync agent, cut from `release/v0.1.2`. It excludes the
desktop-mode work on `main`. Built and run on the NAS as the
`0.1.2-issue202` and `0.1.2-issue208` release candidates.

### Fixed

- Local folder removal is propagated to Drive. An empty, synced Drive folder
  whose local directory was removed is moved to the Drive trash. Folders with
  any remaining child are kept (#174).
- Root guard: a journal entry equal to, or escaping, `local_root` no longer
  counts as adoption evidence. The agent blocks at start if the root is
  missing (#173).
- The MQTT broker connect is non-fatal at agent start. The agent starts when
  the broker is down (#185, slice of #142).
- Unresolved symlinks in the sync root are skipped and reported, not followed
  (#191).
- Throughput counters never report negative byte counts. Unknown-size objects
  count as zero bytes (#201).
- Pushes to Google-native documents (Sheets, Docs) are skipped and reported
  once as a conflict instead of being retried. The Drive document is never
  changed. The bisync pass warns once per dangling shortcut (#202, #208).

### Changed

- `homedrive ctl status` is readable on a terminal (`--format text|json|yaml`),
  with sliding-window throughput over 1 m, 5 m, 1 h, 24 h and 7 d (#195).

### Tests

- The embedded MQTT broker is closed only after its sessions are gone, which
  removes a data race in the broker-restart test (#198). The remaining test
  call sites use the same helper, except the embedded-broker cleanup, whose
  inline client never leaves the broker's client list (#203).

### Known limits

- Google-native documents are not synced. Local copies are reported as
  conflicts, not uploaded.
- A folder removal is refused while the folder holds any child on Drive, even
  a trashed one.

### Upgrade path

Drop-in replacement for v0.1.1. No config, schema or wire-protocol changes
beyond the status schema (2.2).

## homedrive v0.1.1

Maintenance release. No functional changes to the sync engine, CLI, or MQTT
wire protocol since v0.1.0.

### Fixed

- MQTT test suite: eliminated an intermittent CI hang where raw paho test
  clients' `AutoReconnect` could race the embedded mochi-mqtt broker's
  shutdown, deadlocking on its `Clients` RWMutex (#38).

### Documentation

- Refreshed the root `README.md` to reflect v0.1.0 released status.
- Removed stale, duplicate root-level `PLAN.md` and `docs/architecture.md` /
  `docs/dev-environment.md` scaffolding, superseded by `homedrive/PLAN.md`
  and `homedrive/docs/` (#39).

### Upgrade path

No action required. Drop-in replacement for v0.1.0; no config, schema, or
wire-protocol changes.

## homedrive v0.1.0

First tagged release of homedrive, a bidirectional Google Drive sync agent
for headless ARM64 Linux (Raspberry Pi NAS).

All 13 implementation phases from PLAN.md §14 are complete.

### What is included

**Core sync engine**

- Real-time push via fsnotify recursive watcher with 2 s per-path debounce.
- Periodic pull via the Drive Changes API (default every 30 s), with
  `pageToken` persisted across restarts in BoltDB.
- Hourly bisync safety net: full directory diff under a global `sync.RWMutex`
  that blocks push/pull workers during execution.
- Loop prevention: mtime/size guard in the BoltDB journal prevents
  re-uploading files that were just downloaded.

**Directory rename handling**

- inotify cookie-based pairing collapses `mv large_dir new_name` to a single
  Drive API metadata call and a single BoltDB prefix-rewrite transaction,
  regardless of subtree size. Typical 50k-file rename: O(1) Drive calls
  instead of O(50k).
- Both inotify (Linux) and kqueue (macOS, development only) event orderings
  are handled by the rename pairer.

**Conflict resolution**

- Default policy: `newer_wins` — the version with the more recent mtime wins;
  the loser is preserved as `<path>.old.<N>`.
- Alternative policies: `local_wins`, `remote_wins`.
- `<N>` is tracked in the BoltDB journal (not by filesystem listing) to
  prevent races on rapid successive conflicts.
- Every conflict emits MQTT `conflict.detected` and `conflict.resolved` events
  and appends a JSONL line to the audit log.

**Remote filesystem abstraction**

- `RemoteFS` interface implemented by `RcloneFS` (production), `MemFS`
  (tests), `FlakyFS` (error/latency injection), and `DryRunFS` (no-op
  logging when `--dry-run` is set).
- Only the `backend/drive` rclone package is imported; stripped binary
  stays under 25 MB.

**MQTT integration**

- Paho wrapper with LWT (`offline` on unexpected disconnect), auto-reconnect,
  and JSON publishing.
- Home Assistant MQTT Discovery configs published at startup and on
  `POST /reload` (retained).
- Periodic state sensors: status, last push/pull timestamps, queue depths,
  quota usage, 24h conflict count, 24h bytes transferred.
- Event stream: `push.success`, `push.failure`, `pull.success`,
  `pull.failure`, `conflict.detected`, `conflict.resolved`, `dir_rename`,
  `quota.warning`, `quota.exhausted`.

**HTTP control endpoint**

- Listens on `127.0.0.1:6090` (loopback only).
- Routes: `GET /status`, `POST /pause`, `POST /resume`, `POST /resync`,
  `POST /reload`, `GET /healthz`, `GET /metrics`.
- Prometheus metrics exposition on `/metrics`.
- CLI subcommands `homedrive ctl status|pause|resume|resync` call these
  endpoints.

**Quota monitoring**

- Polls `Quota()` every 5 minutes.
- MQTT warning event at `warn_pct` (default 90 %).
- Push workers paused at `stop_push_pct` (default 99 %); pull continues.
- Hysteresis: push resumes only after usage drops below 94 % to prevent
  flapping.

**Systemd packaging**

- Templated per-user unit `homedrive@.service` with systemd hardening
  directives (`ProtectSystem=strict`, `NoNewPrivileges`, `PrivateTmp`, etc.).
- `postinst.sh` applies sysctl (`fs.inotify.max_user_watches=524288`) and
  creates `/var/lib/homedrive` and `/var/log/homedrive`.
- `logrotate` configuration: weekly rotation, keep 12 copies.
- `.goreleaser.yml` produces `.deb` packages for `linux/amd64` and
  `linux/arm64` via nfpm.

**CI / GitHub Actions**

- Workflow: build, test (with race detector), lint (`golangci-lint`),
  coverage gate (> 70 %), binary size gate (< 25 MB).
- Build matrix: `linux/amd64` and `linux/arm64` (QEMU).
- Dependabot configured with grouped rclone updates.

### Binary invariants

| Invariant | Value |
|---|---|
| Stripped binary size | < 25 MB |
| rclone backends registered | 1 (`backend/drive`) |
| Go version | 1.22+ |
| Target platforms | `linux/arm64`, `linux/amd64` |

### Known limitations (v0.1)

- Multi-pair sync (more than one `local_root`/`remote` pair) is not
  supported. Run multiple daemon instances as separate systemd services.
- Google Docs, Sheets, and Slides native formats are skipped with a warning
  (binary export is out of scope).
- The `manual` conflict policy is documented but not implemented; conflicts
  are always auto-resolved.
- Cross-device peer sync (distributed lock, conflict voting) is designed for
  but not implemented. Reserved MQTT namespaces are documented in
  `internal/mqtt/mqtt.go`.
- macOS is not a supported target. The binary builds on macOS for
  development type-checking but FSEvents semantics differ from inotify.

### Upgrade path

v0.1.0 is the first release. No migration is needed.

### Documentation

- [homedrive/README.md](homedrive/README.md) — installation, configuration, CLI usage
- [homedrive/docs/architecture.md](homedrive/docs/architecture.md) — runtime topology and data flows
- [homedrive/docs/conflict-resolution.md](homedrive/docs/conflict-resolution.md) — conflict algorithm
- [homedrive/docs/directory-rename.md](homedrive/docs/directory-rename.md) — rename pairer details
- [homedrive/docs/dev-environment.md](homedrive/docs/dev-environment.md) — macOS dev setup with OrbStack
- [homedrive/docs/home-assistant.md](homedrive/docs/home-assistant.md) — HA entities and automations
- [homedrive/docs/manual-validation.md](homedrive/docs/manual-validation.md) — Pi end-to-end checklist
