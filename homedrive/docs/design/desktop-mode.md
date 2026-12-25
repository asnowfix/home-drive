# Desktop mode: on-demand Google Drive for a Linux desktop (design, accepted: O1)

Status: **accepted, option O1** (maintainer, 2026-11-21): desktop mode in Go,
single executable (`homedrive mount`), built in phases D0-D5 (section 11) with
the decisions of section 12. Tracking epic: #147 (one sub-issue per phase).
Related finding from the trial: #146. Sections 3-7 keep the study as it was
written on 2026-11-15; where `main` changed since (#154, #155, #156, #170),
section 8.8 says what that means for desktop mode.

## 1. Goal

A Linux desktop sees **every Drive file** in its local filesystem. Content is
downloaded **when a file is opened** and kept in a local cache under a
**configurable size cap**. Eviction is **least recently used**. A user can **pin**
a folder ("keep offline") so its content is always local.

Decided by the maintainer, not re-opened here:

- Linux only (Google's own client covers Windows and macOS).
- Google Drive only.
- Per-folder pinning is wanted.
- The NAS mode (the current `homedrive run`) must not regress.
- Updated 2026-11-15: the rclone import allow-list is lifted **for this study**
  and the 25 MB cap was removed (#149: no size limit, must run on a Raspberry
  Pi 3B+ alongside other workloads). The proposed allow-list is in section 6.
- Decisions of 2026-11-15 (section 12): single executable with two modes, no
  offline mode, default cache cap 25% of the cache filesystem.
- Updated 2026-11-15: desktop mode runs on the maintainer's desktop (the host the
  trial ran on), and it starts and stops **with the desktop session**, unlike NAS
  mode, which is a lingering user service.

In scope since #302: Google-native files (Docs, Sheets, Slides, Drawings, ...)
appear as small link files (`<name>.gdoc.html`, `.gsheet.html`, ...) that open
the document in the browser; renaming, moving and deleting them acts on the
Google file. NAS mode is unchanged: it skips Google-native files (#208). How
the names are mapped is in [desktop-guardfs.md](desktop-guardfs.md) and
[desktop-mount.md](../desktop-mount.md#google-files).

Out of scope: exporting Google files to Office/PDF content (they are links, and
their content cannot be written back), Shared Drives (not asked for; rclone
supports them with `team_drive`, but untested here), a GUI beyond a
file-manager emblem (section 9.4, optional).

## 2. Target host (measured 2026-11-15)

| Item | Value |
|---|---|
| Distro | Ubuntu 26.04.1 LTS, x86_64 |
| Kernel | 7.0.0-38-generic |
| FUSE | `fuse3` 3.18.2 (`fusermount3` 3.18.2, setuid helper present), `libfuse3-4` 3.18.2; **no `libfuse-dev`/`libfuse3-dev` headers** |
| `/etc/fuse.conf` | `user_allow_other` **off** (not needed: the mount is only for the user) |
| systemd | 259 |
| Desktop | GNOME Shell 50.1, Wayland, session `ubuntu`; `graphical-session.target` and `gnome-session@ubuntu.target` active in the user manager |
| Linger | `Linger=yes` (the live NAS-mode unit `homedrive.service` is `WantedBy=default.target`) |
| rclone on PATH | distro `rclone v1.60.1-DEV` (2022; **not** used for the trial) |

## 3. Trial: plain `rclone mount` on this host

### 3.1 Setup

- **rclone v1.76.0**, the version `homedrive/go.mod` pins, built from the module
  cache into a scratch directory (`go install github.com/rclone/rclone@v1.76.0`,
  stripped).
- A **temporary copy** of `~/.config/rclone/rclone.conf`, passed with `--config`.
  The live file was never written.
- Scratch Drive folder `gdrive:homedrive-desktop-test`, at the Drive root, outside
  the live agent's `gdrive:Brain`. 60 objects, 165 MiB: eight 20 MiB random files,
  fifty small text files, one nested folder `pinme/sub`. Upload took 37 s.
- Mounted **only that subfolder** on a scratch mount point, outside `~/gdrive`:

```
rclone mount gdrive:homedrive-desktop-test <scratch>/mnt \
  --vfs-cache-mode full --vfs-cache-max-size 50M --vfs-cache-max-age 24h \
  --vfs-cache-poll-interval 10s --poll-interval 15s --dir-cache-time 1h \
  --cache-dir <scratch>/cache --rc --rc-addr 127.0.0.1:5599 --rc-no-auth
```

- `rclone mount` on Linux is `cmd/mount`, which uses `bazil.org/fuse` (pure Go).
  `mount2` (`hanwen/go-fuse`), which section 5 recommends, was **not**
  exercised live. Phase D1 re-runs this matrix on it.
- **Offline simulation without touching the host network:** the second mount ran
  with `HTTPS_PROXY` pointing at a throwaway local CONNECT proxy. Killing that
  proxy cut **only the mount's** traffic (a probe through it then got ECONNREFUSED).
  The live agent was never affected. That mount also had `--contimeout 5s
  --timeout 20s --low-level-retries 2 --retries 1`.

### 3.2 Results

All timings are wall-clock, single samples unless stated, measured 2026-11-15
12:34–19:01 CET on a residential link.

| What | Result |
|---|---|
| First listing of the root (60 entries) | 0.115 s; warm 0.018 s |
| First recursive walk (3 dirs, 62 files) | 0.50 s; warm `find` 0.015 s |
| Open to first byte, uncached 20 MiB file | 0.96 s |
| Full read, uncached 20 MiB file | 3.34 s (about 6 MiB/s including open) |
| Full read, cached 20 MiB file | 0.047 s |
| Small file, uncached / cached | 0.60–0.66 s / 0.014 s |
| Remote change visible in the mount (`--poll-interval 15s`) | 3 s once, then 8.3, 8.8, 8.3, 8.8 s (new file created on Drive by another client) |
| Content of a cached file changed on Drive | new content readable within the same 3 s window |
| Local write visible on Drive | 8 s (default `--vfs-write-back 5s` plus upload) |
| Cache survives unmount and remount | yes: cached files were read at cached speed after remount |

**Eviction under the 50 MiB cap**

- Read `big2`, `big3`, `big1` (again), `big4`. After the next cache poll the cache
  kept `big1` and `big4` and evicted `big2` then `big3`, oldest last access
  first. **Eviction is LRU by access, not by download order.**
- **The cap is soft.** It is only enforced at each `--vfs-cache-poll-interval` tick:
  on disk the cache reached 60 MiB against a 50 MiB cap before the tick removed
  20 MiB. Overshoot is bounded by what is read in one poll interval, plus any file
  that is open (in-use items are never evicted).
- **`touch` does not count as access.** After `touch big1.bin`, `big1` was the next
  file evicted. `stat` does not count either. Confirmed in source:
  `vfs/vfscache/item.go` sets `ATime` only in `open`, `Close` and `readAt`.
  A write counts (it opens and closes the item); a metadata-only update does not.

**Offline** (proxy killed, so no route to Google)

| What | Result |
|---|---|
| List a directory already listed online | 0.019 s, served from the dir cache |
| List a directory **never listed** online (`pinme/sub`) | **blocked 238 s**, killed by `timeout` (rc 124); no error returned in that time |
| Read a cached file | 0.017–0.058 s |
| Read an uncached file (3 files: 20 MiB, 20 MiB, 9 B) | **blocked 150 s each**, killed by `timeout`; rclone logged the download failure only minutes later |
| Create a new file | 0.014 s, readable back at once, queued as a dirty upload |
| Append to a cached file | 0.014 s, queued as a dirty upload |
| `mkdir` / rename / delete | **blocked 207 s / 543 s / 296 s**, killed by `timeout`; rclone logged `Dir.Mkdir failed` and `File.Rename error`. These are **not queued**: they need the remote synchronously |
| Back online (after about 6 h offline) | Queued uploads resumed **only on their own retry timer** (backoff capped at 5 min; tries #48 to #61): the four dirty files reached Drive 1.3 to 5 min after the network returned. Nothing triggers an immediate retry |
| Dirty local file vs the same file edited on Drive meanwhile | rclone uploaded the local version over the newer remote one (`Copied (replaced existing)`), with no check and no copy kept, then saw the remote change and dropped its cache entry (`removed cache file as stale`). See 3.4 for what happened next on Drive |

The offline mount stayed up about 6 h (12:43 to 18:55) because the study session
was interrupted while it was offline. Everything above was measured between
12:34 and 19:01 CET.

### 3.4 Unplanned finding: another homedrive instance syncs the Drive root

Seconds after the upload at 12:34, **every file in the scratch folder had a
`<name>.old.1` twin on Drive** with the original's mtime (`btime` 12:34:38, owner
the maintainer's account). Later edits got one too (`newremote.txt.old.1`,
`prop1..4.txt.old.1`, `localwrite.txt.old.1`). rclone never creates `.old.<N>`
names; homedrive's `newer_wins` does. This host's live agent syncs only
`gdrive:Brain` and logged nothing about the folder. **Some other homedrive
instance is syncing the Drive root** and creates a conflict copy for files that
were simply created remotely. A read-only SSH check of the NAS was refused by
the session's permission policy, so **which host it is was not established.**

It also changed the conflict test: after rclone overwrote the remote `s10.txt`
with the older local edit, the final state on Drive was `s10.txt` = the newer
remote edit and `s10.txt.old.1` = the local edit (23 B, mtime 12:51). The earlier
9-byte `s10.txt.old.1` was **replaced**, not renumbered to `.old.2`. That is the
other agent's behaviour, not rclone's, and it is filed as #146
because it may bear on #83 (deep `.old.1` chains). It also means **a mount and a
root-syncing homedrive on the same Drive will fight**, which section 10 must
account for.

### 3.3 What the trial says

`rclone mount` already does most of the goal: full listing, download on access, a
size-capped LRU cache that survives restarts, write-back, and Drive-change polling
in under 10 s. It does **not** do:

1. **Pinning.** No API to exclude files from eviction.
2. **Touch-as-access.** Metadata updates do not refresh LRU position.
3. **A hard cap.** It is a periodic soft cap.
4. **Fail-fast offline.** Uncached reads, listing an unlisted folder, `mkdir`,
   rename and delete all block for 2.5 to 9 minutes instead of returning `EIO`
   quickly, even with short `--contimeout`/`--timeout`; a file manager browsing an
   unlisted folder freezes. Back online, queued uploads wait up to 5 min for
   their own backoff timer.
5. **Conflict preservation.** When a cached file is dirty and Drive changed
   meanwhile, rclone keeps the local version and overwrites the remote one
   (`item.go:925`, "remote object has changed but local object modified -
   keeping it"). Drive keeps revisions, but there is no `.old.<N>` and no event.
6. **Observability.** Only rclone's own `rc` HTTP (`vfs/stats`: cache bytes, files,
   uploads queued and in progress). No MQTT, no Home Assistant discovery, no
   journal.
7. **Session lifecycle.** A unit is needed either way (section 9).

## 4. Options

| | Option | What it is | Covers |
|---|---|---|---|
| **O0** | Supported `rclone mount` unit plus docs | A `homedrive-desktop.service` user unit and a page in `homedrive/docs/` that runs a pinned rclone release with tested flags. No Go code. | Everything in 3.3 except 1–6. Pinning approximated by a timer that `cat`s pinned folders (fragile, see 8.2). |
| **O1** | Desktop mode in Go, rclone VFS as a library, **no rclone fork** | A homedrive binary/mode that builds an `fs.Fs` for Drive, **wraps it** in a homedrive `Fs` (bounded timeouts, conflict check, events), hands it to `vfs.New` and mounts it with `cmd/mount2`. Pinning by keeping pinned items recently used. | 1 (soft, see 8.2), 4, 5, 6, 7. Not 2 or 3. |
| **O2** | O1 plus a small upstream rclone change | Contribute an eviction filter (`vfscommon.Options.CacheKeep func(name string) bool` or similar) and touch-as-access to rclone. Until it lands, carry it as a `replace` against a fork. | All of 1–7. |
| **O3** | Own FUSE layer and own cache, no rclone VFS | Write the VFS and cache from scratch over `go-fuse`. | Everything, at several thousand lines; reimplements what rclone already does well. **Not recommended.** |

**Recommendation: O1, with O2's upstream patch attempted in parallel and adopted
only if it is accepted upstream.** Do not fork rclone long-term. If the maintainer
would rather spend nothing yet, **O0 is a real option**: it delivers on-demand
access and an LRU cache today, and the trial shows how it fails (no pinning,
freezes offline, silent remote overwrite). Ship O0's unit and docs as Phase D0
either way; it is the fallback and the baseline everything else is compared to.

## 5. rclone packages and the FUSE library

Desktop mode needs, beyond what NAS mode already imports:

| Package | Why |
|---|---|
| `github.com/rclone/rclone/vfs` | The VFS: directory cache, file handles, write-back |
| `github.com/rclone/rclone/vfs/vfscommon` | VFS options (cache mode, max size, max age, poll interval) |
| `github.com/rclone/rclone/cmd/mountlib` | Mount point lifecycle, options, unmount on signal |
| `github.com/rclone/rclone/cmd/mount2` | FUSE binding via `hanwen/go-fuse/v2` (registers with `mountlib`) |

`vfs/vfscache` stays **internal to `vfs`**; homedrive reads cache state through
`vfs.VFS.Stats()` rather than importing it.

Importing `cmd/mount2` also links rclone's `cmd` package (its cobra flag registry).
That cost is inside the measured sizes below.

**FUSE library choice**

| rclone package | Library | cgo | Build/packaging impact |
|---|---|---|---|
| `cmd/mount2` (**recommended**) | `hanwen/go-fuse/v2` v2.11.0 | **no** | `CGO_ENABLED=0` cross-compiles to arm64 as today. Runtime needs the `fusermount3` setuid helper (package `fuse3`, present on this host). |
| `cmd/mount` | `bazil.org/fuse` | no | Same as above, uses `fusermount`. It is what `rclone mount` runs on Linux and what the trial exercised. The library itself sees little upstream activity. |
| `cmd/cmount` | `winfsp/cgofuse` + libfuse | **yes** | Needs `libfuse-dev` headers at build time (**not measured here**: `fuse.h` missing on this host) and a cross C toolchain for arm64 (not installed). Breaks the current pure-Go goreleaser build. **Rejected.** |

Recommend `mount2`: pure Go, keeps the cross-compiling release pipeline as it is,
and `go-fuse` is actively maintained. **Caveat:** the trial exercised `cmd/mount`,
not `mount2`. Phase D1's first deliverable is the same measurement matrix on
`mount2`, and falling back to `cmd/mount` costs one import line.

**D1 finding (fuse3 3.18.2, Ubuntu 26.04), corrected:** `mount2` (go-fuse v2.11.0)
first failed to mount with `file descriptor 3 is not a socket, can't send fuse fd`.
This was first blamed on go-fuse and fuse3. It is not a go-fuse or fuse3 defect:
Ubuntu's AppArmor user-namespace restriction (the enforcing `fusermount3` profile)
denies the FUSE control socket when the **parent process is confined**, for example
the snap-packaged `go` under `go test` or `go run`. An unconfined parent (a login
shell, a desktop session, a systemd user unit) mounts fine, so `mount2` stays the
choice. See #184 and `homedrive/docs/dev-environment.md`, "FUSE tests and the snap
go command".

## 6. rclone allow-list (accepted with O1)

Today (`AGENTS.md`, `homedrive-rclone-import` skill) the whole module may import:

```go
_ "github.com/rclone/rclone/backend/drive"
"github.com/rclone/rclone/fs"
"github.com/rclone/rclone/fs/config/configfile"
"github.com/rclone/rclone/fs/operations"
"github.com/rclone/rclone/fs/sync"
```

Proposed: keep that list for NAS code, and allow **only the desktop code paths**
(the package `homedrive/internal/desktop` and the `mount` subcommand wiring,
`homedrive/cmd/homedrive/mount*.go`) to add:

```go
"github.com/rclone/rclone/vfs"
"github.com/rclone/rclone/vfs/vfscommon"
"github.com/rclone/rclone/cmd/mountlib"
_ "github.com/rclone/rclone/cmd/mount2"
"github.com/rclone/rclone/fs/rc"   // vfs.Stats() returns rc.Params; in-process vfs/queue-set-expiry
```

`fs/rc` is already linked by `vfs` (no size cost); listing it makes the
in-process rc calls of section 8.4 explicit. The rc **HTTP server**
(`fs/rc/rcserver`) is **not** on the list: homedrive's own HTTP port serves status.

The `internal/rcloneclient`-only rule becomes "`internal/rcloneclient` and
`internal/desktop`". The CI check gains a second grep: any import of the four
desktop packages outside `internal/desktop` and the `mount` subcommand fails.
Still exactly one backend (`backend/drive`). If #86 lands first (drop
`configfile`), the desktop list follows it.

## 7. Binary architecture: two options, measured

Both options keep the code in the one existing Go module. Sizes are stripped
(`-trimpath -ldflags="-s -w"`), `CGO_ENABLED=0`, rclone v1.76.0, current `main`
plus size probes that keep the VFS and `mount2` code reachable (checked with
`go tool nm`: 1,111 `go-fuse`/`vfs` symbols linked, 0 `watcher`/`syncer` symbols
in the desktop-only probe). Measured 2026-11-15.

| Binary | linux/amd64 | linux/arm64 | vs today |
|---|---|---|---|
| `homedrive` today (NAS) | 24,363,168 B | 22,610,080 B | baseline |
| **(a)** `homedrive` NAS, unchanged | 24,363,168 B | 22,610,080 B | 0 |
| **(a)** `homedrive-desktop` (config, rcloneclient, store, mqtt, http metrics, oldsuffix, vfs, mount2; no watcher/syncer) | 25,768,096 B | 23,920,800 B | +1.40 / +1.31 MB |
| **(b)** single `homedrive` with desktop mode, `mount2` | 26,292,384 B | 24,379,552 B | **+1.93 / +1.77 MB** |
| (b) same with `cmd/mount` (bazil) instead | 26,222,752 B | 24,314,016 B | +1.86 / +1.70 MB |
| (b) same with `cmount` (cgo) | not measured (no `fuse.h`) | not measured (no cross toolchain) | |

The 25 MB guard these figures were measured against was removed by #149: there
is no size limit any more, only the rule that homedrive must run on a Raspberry
Pi 3B+ alongside other workloads (AGENTS.md "Target hardware").

| | (a) Dual executables | (b) Single executable, two modes |
|---|---|---|
| Shape | `cmd/homedrive` (NAS) + `cmd/homedrive-desktop` | `homedrive run` (NAS) + `homedrive mount` (desktop) |
| cgo | no | no |
| NAS binary | unchanged, keeps its guard | carries FUSE code it never runs (+1.9 MB) |
| Packaging | goreleaser: second `builds:` entry; either one `.deb` with both binaries or a second `homedrive-desktop` `.deb` that `Depends: fuse3`. The NAS `.deb` does not need `fuse3`. | One build; the `.deb` gains `Recommends: fuse3` (NAS installs skip it with `--no-install-recommends`) |
| Config | `~/.config/homedrive/desktop.yaml` (own schema) | same file split by mode, or a second file; one loader with a `mode:` key |
| systemd | `homedrive.service`/`homedrive@.service` (NAS, unchanged) + `homedrive-desktop.service` (session-bound) | same two units, both running `homedrive` with different subcommands |
| Test/CI | Two build targets, two size checks, desktop FUSE tests need `/dev/fuse` (Linux runners have it; `-short` skip elsewhere). NAS tests untouched. | One build, one size check at a raised budget; desktop tests as in (a) |
| Code sharing | Shared `internal/` packages; each `cmd/` wires its own | Shared `internal/`; `main` dispatches by subcommand |
| Allow-list enforcement | Per directory, mechanical (grep) | Per package inside one binary; the NAS binary still links the desktop packages |
| Risk to NAS | None at runtime or size | NAS process links FUSE and VFS init code; `init()`s from `cmd/mount2`/rclone `cmd` run in the NAS process too |

**Decision (maintainer, 2026-11-15): (b), a single executable with two modes.**
The dual-binary saving is about 0.5 MB, and the size guard that motivated (a) is
gone. One build, one `.deb`, one config loader, no duplicated wiring. The NAS
process links the FUSE/VFS packages but never initialises a mount; D1 must check
that no rclone `cmd`/`mount2` `init()` does work at NAS start-up (memory, flags)
and record the arm64 RSS of NAS mode before and after on a Pi 3B+-class host.

### 7.1 Measured in D1: what NAS mode pays (issue #176)

D1 (`homedrive mount` linked into the one binary) measured against `main`
(c3439ce) on the same machine, 2026-11-21. **No Raspberry Pi and no qemu-user
were available, so the runtime figures are linux/amd64, not arm64** (24-core
x86_64 desktop host, Go 1.27.4); only the binary size is also given for arm64.
Each runtime figure is the median of 15 runs, alternating main and branch.
The NAS start-up path is `homedrive run --config <c>` with an empty
`rclone.conf` (no remote section): it loads the config, opens the journal and
audit log, and fails at "didn't find section in config file" before any token
or network use, so no Google call is made. The NAS itself was not used.

| Metric | `main` | D1 branch | Delta |
|---|---|---|---|
| Stripped binary, linux/arm64 | 22,741,152 B | 24,576,160 B | +1,835,008 B (+1.75 MiB) |
| Stripped binary, linux/amd64 | 24,531,104 B | 26,554,528 B | +2,023,424 B (+1.93 MiB) |
| `inittrace`: package inits (amd64) | 265 | 280 | +15 |
| `inittrace`: init time, summed | 11.0-11.2 ms | 14.6-17.6 ms | about +3.5 to +6 ms (noisy) |
| `inittrace`: init allocations (bytes) | 2.21 MB | 2.54 MB | +0.33 MB |
| `inittrace`: init allocations (count) | 27,190 | 29,030 | +1,840 |
| Peak RSS, NAS start-up path (amd64) | 21.6-21.9 MiB | 23.0-23.2 MiB | about +1.7 MiB |
| Wall time, NAS start-up path (amd64) | 16.8-17.1 ms | 18.8-19.6 ms | about +2 ms |

**Reading:** NAS mode does get a little heavier at start-up, it is not free:
15 more package `init()`s run in every NAS process. The heaviest new ones are
`cmd/mount2` (1.5 ms, 154 KB, 400 allocations: it registers rclone's mount
flags and a cobra command in its `init()`), `fs/rc/rcserver` (0.30 ms, 15 KB;
pulled in by `mountlib`, although the allow-list does not name it),
`vfs/vfscommon` (0.25 ms, 18 KB) and `cmd/mountlib` (0.14 ms, 14 KB). None of
them starts a goroutine or opens a file (they only register flags and options),
so steady-state RSS is expected to move by the same ~1.7 MiB at most, but a
steady-state arm64 run on a Pi 3B+ is **not measured**. These `init()`s cannot
be avoided without forking rclone or splitting the binary (option (a)), which
the maintainer ruled out; the maintainer decides whether about 2 MiB RSS and
a few ms of start-up are acceptable on a Pi 3B+.

## 8. Design

### 8.1 Runtime topology

```
homedrive mount (desktop mode of the single binary, started by the graphical session)
  mount2 (go-fuse) ──▶ rclone vfs.VFS (dir cache, LRU file cache, write-back)
                          │
                          ▼
                     desktop.GuardFs  (homedrive's fs.Fs wrapper)
                       - conflict check before Update/Put (newer_wins, .old.<N>)
                       - IssueTable (last failed transfer per path), change-feed
                         tee, deletion records, .Trash-* guard at the root
                       - conflict events: audit log now, MQTT in D5 (no store journal)
                          │ g.remote
                          ▼
                     boundedFs  (D2: per-call deadline, breaker, reachability;
                                 desktop-guardfs.md)
                          │
                          ▼
                     backend/drive fs.Fs (rclone.conf via configfile)
  pinner     ── walks pinned folders, keeps them listed and recently read
  control ── HTTP over a Unix socket, <runtime_dir>/control.sock (no TCP; nautilus-extension.md 6.6.1)
  mqtt ── homedrive/<host>/<user>/desktop/... (section 8.6)
```

The `GuardFs` wrapper is the key seam. rclone's VFS calls the `fs.Fs` and
`fs.Object` interfaces for every remote operation, so wrapping the Drive `Fs`
gives homedrive one place to observe and veto remote I/O without forking rclone.

### 8.2 Pinning

Config: `pins: ["Documents/Taxes", "Projects/current"]`, also `homedrive
pin <path>` / `unpin <path>` over the HTTP control port, persisted in the store.

**O1 (no fork): keep pinned content warm.**

- After each cache-clean tick (the VFS poll interval) and after every Drive change
  under a pinned folder, the pinner walks the folder through the VFS and
  **opens and reads one byte** of each pinned file. That makes the item resident
  and refreshes `ATime`, so unpinned items are always evicted first.
- It keeps pinned folders' directory listings warm (`--dir-cache-time` long, plus
  a `vfs` refresh) so they **list offline** (the trial's 238 s hang).
- Invariant: **the pinned set must fit in the cap with headroom.** The pinner
  computes the pinned total from the listing and refuses a pin (HTTP 409, MQTT
  `pin.rejected`) when pinned bytes exceed, say, 80% of the cap. Without that,
  LRU would evict pinned files under pressure.
- Weakness: it is "pinned by being recently used", not a guarantee. A burst of
  large reads between two ticks can still evict a pinned file (the cap is soft,
  section 3.2), and the next tick re-downloads it. Reading one byte of a sparse
  cache file does not download the whole file either: the pinner must read each
  file fully once after a change (rclone caches by ranges).

**Files added after the pin (#328).** A pin covers the folder, not the files that
existed when it was made. A file that appears later is pinned too: it is read in
full into the cache and counted in the root's size, whether it came from Drive
(the change poll) or from the mount (GuardFs reports a create, write, copy or
move into the folder after the remote call succeeded, and the pinner revisits
that root after its 2 s debounce instead of waiting for the one-minute pass).
Each pass refreshes the root's size from the listing it just made. The in-memory
total (`pinned_bytes` in `GET /v1/mount`) follows every pass; `pins.json` is
rewritten at most every 30 s for size changes alone, and on stop. If growth
pushes the total over the 80% limit, nothing is unpinned: the agent logs a WARN
and `pinned_bytes` exceeds `pin_limit_bytes` in the mount document.

**O2 (upstream patch): a real keep-set.** Add to `vfscommon.Options` a predicate
consulted in `purgeOverQuota`/`purgeOld` and make `Setattr`-mtime refresh `ATime`.
That is two small changes in `vfs/vfscache/cache.go` and `item.go`; whether
upstream accepts it is unknown. Pinned bytes are then excluded from the cap and
the 80% rule becomes a separate `pinned_max` budget.

O0's equivalent (a timer that runs `cat` over pinned folders) has O1's weakness
plus no cap check and no offline listing guarantee.

### 8.3 Cache cap and eviction

- `cache.max_size`: default **25% of the size of the filesystem holding the cache
  dir** (256 GiB on the current desktop host, 1 TiB disk), overridable with an
  absolute size (decision, 2026-11-15). `cache.max_age` (default 0: no age limit),
  `cache.min_free_space` (default 5 GiB; rclone's `--vfs-cache-min-free-space`),
  cache dir `$XDG_CACHE_HOME/home-drive` (rule below).
- **`max_age: 0` needs a mapping (found in D1, rclone v1.76.0).** In rclone,
  `--vfs-cache-max-age 0` does not mean "no limit": cache cleaning calls
  `purgeOld(0)` and `Item.RemoveNotInUse` treats `maxAge == 0` as "remove every
  item not in use" (`vfs/vfscache/item.go`), at every poll and once at start-up.
  `desktop.yaml` keeps `0` (default) as "no age-based eviction" and hands rclone a
  100-year age instead; a test pins the mapping.
- **Where files go (XDG rule, decided 2026-11-21).** One resolver per kind
  (`internal/desktop/paths.go`), every one overridable in `desktop.yaml`; a
  relative or empty `XDG_*` value is ignored, as the XDG specification requires:

  | Kind | Default | Fallback | Key |
  |---|---|---|---|
  | Cache | `$XDG_CACHE_HOME/home-drive` | `~/.cache/home-drive` | `cache.dir` |
  | State | `$XDG_STATE_HOME/home-drive` | `~/.local/state/home-drive` | `state_dir` |
  | Runtime | `$XDG_RUNTIME_DIR/home-drive` | `<state dir>/run` (XDG defines none) | `runtime_dir` |
  | Config, token | `$XDG_CONFIG_HOME/homedrive/{desktop.yaml,rclone.conf}` | `~/.config/homedrive/` | `--config`, `token_file` |

  rclone's VFS writes **only** below the cache dir: `vfs/<remote>/` (data) and
  `vfsMeta/<remote>/` (metadata). Checked in v1.76.0: `vfscache.New` builds both
  from `config.GetCacheDir()`, which homedrive sets to `cache.dir`; the FUSE test
  runs with `HOME` and every `XDG_*` pointed at an empty directory and asserts
  nothing appears there and that the cache dir holds only `vfs`, `vfsMeta` and
  homedrive's marker file.
- `cache.poll_interval` 10 s: the soft-cap overshoot is bounded by one interval
  of reads; 10 s keeps it small.
- LRU by **open/read/close/write** is rclone's behaviour; **touch is not**.
  Accepted by the maintainer (2026-11-15), so O2 is not needed for eviction.
- Dirty (not yet uploaded) items are never evicted (rclone guarantees this).

### 8.4 Offline: not supported (decision, 2026-11-15)

A Linux desktop is treated as **always online**. There is no offline mode, no
connectivity probe and no queueing of metadata operations:

- Reads of cached content are served by the VFS as usual.
- Any operation that needs Drive while it is unreachable (read of uncached
  content, listing an uncached directory, `mkdir`, rename, delete) returns
  **`EIO`**. The trial showed rclone blocking 150 to 543 s instead, even with
  `--contimeout 5s --timeout 20s`. The bound is applied in `GuardFs`
  (`boundedFs`, desktop-guardfs.md), because the time goes into the Drive
  pacer's escalating shared sleep and the OAuth refresh loop, which ignore
  deadlines; rclone options alone cannot bound them. The options are set too
  (below). An operation returns `EIO` within `remote.call_timeout` (5 s by
  default), and at once while Drive stays unreachable (see "Reachability").
  Bounds are per class: metadata calls get `call_timeout` for the whole call; a
  listing gets it to the first page and between pages, so a large folder is
  not cut while pages keep arriving; a download gets it until the first byte;
  an upload has no total deadline (nobody waits on it: the write-back queue
  uploads it) and, while Drive is unreachable, fails at once except for one lookup
  probe per 5 s. A download that stalls
  after its first byte takes about 30 s (`idle_timeout`) plus 55 s (rclone's
  downloader retry) to fail *(inferred from rclone's code, not measured)*.
  **`EIO` on a mutation (mkdir, rename, delete) does not prove it was not
  applied**: a request sent before the deadline can still take effect on Drive.
  The bounds are `desktop.yaml` keys (the `remote` key is either the remote
  string or a mapping):

  ```yaml
  remote:
    name: "gdrive:"       # default; the plain form `remote: gdrive:` still works
    call_timeout: 5s      # one metadata call; 0 disables, else 1s to 120s
    idle_timeout: 30s     # stalled connection (rclone Timeout); >= call_timeout
  ```

  Desktop mode also sets rclone `ConnectTimeout` 5 s, `Timeout` to
  `idle_timeout` and `LowLevelRetries` 3 (`prepareRclone`; NAS mode keeps
  rclone's defaults). `remote.call_timeout: 0` removes the deadlines, but the
  breaker below still runs.
- **Reachability and the breaker.** One timeout per call would still make a
  file manager wait `call_timeout` for every call. `boundedFs` therefore keeps a
  small breaker: a network-class failure (refused or timed-out connection, DNS
  failure, dropped connection) or a timeout marks Drive unreachable, and later
  calls fail at once with `EIO`, except one probe per 5 s (a real user or
  write-back call, never synthetic traffic: an idle mount sends nothing). Any
  successful answer closes it. A timeout does not open it if a call succeeded
  within the last `call_timeout`, so a throttled Drive is not reported as an
  outage. A Google API error (403, 404, an `invalid_grant`) counts as
  reachable. This bends the earlier "no connectivity probe" rule: the breaker is
  the memory of the last result, not a monitor. The state is `drive.reachable`
  in `GET /v1/mount` (`null` until the first call; `last_ok` and `last_error`
  are UTC times), a `mount` record in the change feed on each change, and one
  INFO log line (`op=drive_reachable`). Abandoned calls are capped at 16 alive
  at once. Rename and copy refuse a destination whose lookup just timed out
  (the VFS ignores that error and would create a duplicate).
- **Failed transfers** are kept per path, last failure only, in a table of 1,000
  paths (`IssueTable`, served as `issue` in `POST /v1/status`). An open refused
  because Drive is unreachable is not recorded.
- Writes to already-open or cached files may still be queued as dirty uploads by
  the VFS; they are uploaded when Drive is reachable again and go through the
  conflict check of section 8.5, which closes the trial's "offline edit
  overwrote a newer Drive version" finding.

### 8.5 Conflicts: newer_wins and `.old.<N>`

Detailed design: [`desktop-conflicts.md`](desktop-conflicts.md) (phase D4,
#179, epic #243). What was built:

- Same policy and naming as NAS mode (PLAN.md §11), reusing `internal/oldsuffix`.
- `GuardFs` (`internal/desktop/guardfs.go`) wraps the Drive `fs.Fs` handed to
  `vfs.New`, because rclone has no pre-upload hook: a dirty item is uploaded by
  `Item._store` through `operations.Copy` on that `fs.Fs`. `GuardFs.Put` and
  `guardObject.Update` run the conflict check, then upload.
- The version the local edit started from (the "base") comes from rclone's own
  per-item cache metadata (`vfsMeta`, read through `cacheprobe`), plus two
  bounded in-memory tables: a snapshot kept when a dirty file is renamed, and
  the last version transferred. There is no fingerprint journal in the store.
  With no base, the remote counts as changed only if it is more than one second
  newer than the local write.
- A conflict exists only when both sides changed. Content equal on both sides
  is not one, nor is a remote touch that leaves the MD5 alone:
  - local newer: server-side copy of the remote to `<path>.old.<N>` on Drive,
    then update `<path>` in place by its Drive ID (`<path>` keeps its ID,
    shares and revisions);
  - remote newer: upload the local content as `<path>.old.<N>` on Drive, hand
    the VFS a rebased object so the write-back finishes, and tell the VFS the
    directory changed so it fetches the winner (measured: served within about
    10 ms of the resolution on a local-backend remote; a Drive remote adds its
    listing and download round trips);
  - remote deleted or renamed while edited: the edit is kept as a new file at
    `<path>` (NAS mode's delete-vs-modify).
- No conflict chains: a file that is itself a `.old.<N>` copy (any prefix
  reached by trimming suffixes exists in the cache or on Drive) is never
  checked; `<N>` is free on Drive, in the cache and among resolutions in flight.
- A touch of a dirty file does not stamp the remote (it would give the winner
  the touch time); the new mtime travels with the upload.
- Google files are link files (#302): a write to one is refused, so they never
  reach conflict detection.
- `conflict.detected` / `conflict.resolved` events use the `syncer.Publisher`
  method set; desktop mode wires no publisher until D5 (#180), so for now they
  are logged (slog) and written to `<state_dir>/audit.jsonl`.

This replaces rclone's silent "keep local, overwrite remote". Measured limits
(desktop-conflicts.md section 14): a dirty file
that the VFS re-lists without a Drive change notification (the Drive poll is
failing, or the directory listing expired first), is then re-opened with I/O and
touched, loses its base and the conflict is missed (#287); and a restart loses
the snapshot and transfer tables (the item metadata still gives the base).

Pending the maintainer's agreement (desktop-conflicts.md section 14, questions
1 and 3): reading the base from rclone's item metadata instead of a fingerprint
journal in `internal/store`, and the "no base" mtime rule.

### 8.6 Observability

- MQTT via the existing `internal/mqtt` wrapper, HA discovery, LWT. Base topic
  `homedrive/<host>/<user>/desktop/`. NAS mode and desktop mode can run on the
  **same host as the same user** (this host does), so they must not share
  `homedrive/<host>/<user>/` or the HA device id; desktop uses device id
  `homedrive_<host>_<user>_desktop`.
- Entities: `status` (`mounted`, `offline`, `error`), `cache_used_bytes`,
  `cache_cap_bytes`, `pinned_bytes`, `uploads_queued`, `uploads_in_progress`,
  `conflicts_24h`, `last_remote_change`, `online`. Values come from
  `vfs.VFS.Stats()` (the same data as the trial's `vfs/stats`).
- Events: `conflict.*`, `pin.added`, `pin.removed`, `pin.rejected`,
  `cache.evicted` (rate-limited), `offline`, `online`, `oauth.refresh_failed`.
- Control channel: HTTP over the Unix socket `<runtime_dir>/control.sock`, no TCP listener (nautilus-extension.md section 6.6.1; supersedes `127.0.0.1:6091`). NAS mode keeps 6090.
- slog JSON to the journal (`journalctl --user -u homedrive-desktop`).

### 8.7 What is reused and what is not

| Package | Desktop mode |
|---|---|
| `internal/rcloneclient` | **Reused** for building the Drive `fs.Fs` from `rclone.conf`, OAuth health and `Quota`. Its `RemoteFS` interface is not what the VFS needs (the VFS takes an `fs.Fs`), so `GuardFs` wraps the raw `fs.Fs`, and `rcloneclient` exposes a constructor for it. |
| `internal/store` | **Partly reused**: the auditor (conflict lines in `audit.jsonl`). No fingerprint journal and no `.old.<N>` index: the base comes from rclone's item metadata and `<N>` from the Drive listing (section 8.5). |
| `internal/oldsuffix` | **Reused** as is (`.old.<N>` format, `NextOldN`, the copy rule). |
| `internal/mqtt` | **Reused** (publisher, HA discovery, LWT), new entity set. |
| `internal/http` | **Reused** (server, metrics), new handlers. |
| `internal/config` | Partly: a new `desktop` section or file. |
| `internal/quota` | **Reused** (quota alerts). |
| `internal/pathfilter` | Optional: exclude patterns hidden from the mount. |
| `internal/watcher` | **Not used**: the FUSE layer sees every write; there is nothing to watch. |
| `internal/syncer` (push queue, puller, bisync) | **Not used**: rclone's VFS write-back and change polling replace them. |

### 8.8 What changed on `main` since the study, and what it means here

- **Root guard (#170).** NAS mode pauses when `local_root` is missing or is not
  the synced tree. Desktop mode has no sync root, but the same failure has two
  forms here, both checked in D1 before mounting: (1) the mount point must be an
  existing, empty directory that is not already a mount (never mount over
  content, never stack a second mount); (2) the cache directory must exist on
  the filesystem it was first created on (a marker file with the device id in
  the cache dir), so an unmounted or swapped disk does not silently refill a
  cache on another filesystem or re-upload a stale dirty cache. On failure the
  process exits non-zero with a clear log line; systemd's `Restart=` retries.
- **Local trash (#155).** NAS mode moves local deletions to the freedesktop.org
  trash. Desktop mode never deletes user data locally: cache eviction drops a
  copy whose master is on Drive, so `internal/trash` is **not** used for the
  cache. A delete through the mount deletes on Drive, and rclone's Drive
  backend sends it to the **Drive trash** (`use_trash`, default true): that is
  the recovery path, and desktop mode must keep that default. Measured on
  2026-12-06 (#254): GLib does create `.Trash-<uid>` at the mount's top, a
  folder **on Drive** outside Drive's own trash, and the `x-gvfs-notrash` mount
  option does not reach GLib through `rclone mount` (it is a userspace option
  that only util-linux `mount(8)` writes to `/run/mount/utab`; go-fuse's mount2
  has no such path). So `GuardFs` hides `.Trash` and `.Trash-<digits>` at the
  mount root (listings omit them, lookups answer not-found) and refuses to
  create or move into them with `EPERM` (`trashguard.go`, #262), the names NAS
  mode already excludes. A folder of that name that already exists on Drive is
  hidden, never deleted. `mkdir` and a folder rename get the `EPERM` at once; a
  *file* created at such a name succeeds in the VFS and fails when the
  write-back uploads it, because the VFS calls the remote only then. The
  refusal is recorded as an upload issue (`upload_failed`, so the user sees a
  reason), at the cost of one table entry and one feed record per write-back
  retry (at most about 12 an hour). The file stays dirty, so every unmount
  waits the full `flush_timeout` (30 s) for it and logs "uploads still
  pending". GNOME's own trash flow uses `mkdir`, which is refused at once; this
  needs a deliberate `touch`. GLib is expected to fall back to "Delete permanently",
  whose effect is the Drive trash; what GNOME Files shows is not yet checked by
  hand (D3 checklist).
- **Mass-deletion guard (#156).** It guards bisync, which desktop mode does not
  run. `rm -rf` through the mount deletes on Drive one call per item, like any
  file manager on a network filesystem; the Drive trash is the safety net. No
  guard is planned in D1-D5 (no observed incident; it would need a deletion
  rate limiter in `GuardFs`). Can be added later as its own issue.
- **Delete echo (#154) and unsafe Drive paths (#161).** Not applicable as such:
  there is no puller writing local files and no push queue. Drive names that
  are not valid local names are rclone's VFS encoding problem, not homedrive's.
- **Change-ID resolution (#163).** Not applicable: the VFS polls Drive changes
  itself.

## 9. Session lifecycle

### 9.1 systemd user unit bound to the graphical session (recommended)

Shipped as `homedrive/linux/homedrive-desktop.service` (D3.2, #275). The full
text and the reason for each directive are in
[desktop-session.md](desktop-session.md) 6.1 and 6.2; the user docs are
[../desktop-mount.md](../desktop-mount.md). In short:

- `PartOf=`, `After=` and `Requisite=graphical-session.target`;
  `WantedBy=graphical-session.target`.
- `Type=notify`: homedrive itself sends `READY=1` once the mount and the control
  socket are up (`internal/desktop/notify.go`), not mountlib.
- `ExecStart=/usr/bin/homedrive mount`, the path of the `.deb`. A checkout
  install overrides it with a drop-in. No `ExecStop=`.
- `TimeoutStopSec=45`, `Restart=on-failure`, `RestartSec=10` rising to 120 s
  (`RestartSteps=4`, `RestartMaxDelaySec=120`), `StartLimitIntervalSec=0`.
- **No hardening directives.** `fusermount3` is setuid and `NoNewPrivileges=`
  breaks it; in a user manager several other options imply it.
- **Packaging:** the `homedrive` `.deb` installs the unit disabled in
  `/usr/lib/systemd/user/` (not a conffile) and `Recommends: fuse3`.
  On `configure` (install, upgrade and downgrade alike) `postinst.sh` runs
  `systemctl try-restart` on the NAS system units and, for each running user
  manager, `systemctl --user daemon-reload` then `try-restart` on
  `homedrive-desktop.service` (#304; maintainer decision
  2026-12-11), so a running agent never keeps the previous binary. `try-restart`
  leaves a stopped or disabled unit stopped, and a failed restart only prints
  a warning. The user manager is reached with
  `runuser -u <user> -- env XDG_RUNTIME_DIR=/run/user/<uid> systemctl --user`,
  not `systemctl --user -M <user>@` (systemd 248+). `homedrive-nautilus` is
  not restarted (Nautilus cannot reload an extension).
  Consequences: the restart unmounts `~/HomeDrive`, so files open in
  applications get I/O errors until the mount is back; dirty files in the VFS
  cache survive and upload after the restart
  (`TestGuardRealVFS_RestartUploadsDirty`); and the stop waits for the flush,
  up to `shutdown.flush_timeout` (30 s) per user.

- `WantedBy=graphical-session.target` starts it when GNOME brings the session up;
  `PartOf=` stops it when the session target stops at logout.
- **Linger does not need to be off.** This host keeps `Linger=yes` for the NAS
  unit. Linger keeps the user manager alive after logout, but
  `graphical-session.target` still stops at logout, and `PartOf=` stops the
  desktop unit with it. What must **not** happen is `WantedBy=default.target`
  (that is what NAS mode uses, and with linger it would mount at boot without a
  session).
- Checked on this host: GNOME 50.1 runs its session through systemd user units
  (`gnome-session@ubuntu.target` and `graphical-session.target` are active), so
  this works here. KDE Plasma (6.x) and recent GNOME both do this; some lighter
  desktops do not start `graphical-session.target`.

### 9.2 XDG autostart `.desktop` entry (alternative)

`~/.config/autostart/homedrive-desktop.desktop` with `Exec=homedrive
mount`. On this host systemd's `systemd-xdg-autostart-generator` turns it into an
`app-homedrive\x2ddesktop@autostart.service` unit anyway. It works on desktops that
do not start `graphical-session.target`, but gives no `Restart=`, no
`TimeoutStopSec`, and less control over stop ordering at logout.
**Recommend the systemd unit; ship the `.desktop` file only as a documented
fallback** for desktops without `graphical-session.target`. The entry carries
`X-GNOME-HiddenUnderSystemd=true`, which makes the generator and a
systemd-managed gnome-session skip it, so file and unit cannot start two agents
(from the generator's man page; untested, checklist item I3). Limits: no
restart, no stop timeout, and the logout signal depends on the desktop: a
SIGHUP would kill the agent without a flush, because only SIGTERM and SIGINT are
handled (not established). The entry is in [../desktop-mount.md](../desktop-mount.md).

### 9.3 Logout, suspend, resume

- **Logout:** SIGTERM. In order: the control socket closes (pinner up to 2 s,
  control server up to 2 s); `STOPPING=1` is sent; homedrive waits for
  queued and in-progress uploads and for items marked `Dirty` in the cache
  metadata (a file open for write is dirty from its first write) for up to
  `shutdown.flush_timeout` (default 30 s); then the unmount (about 1 s). rclone does not
  do the wait for us (checked against v1.76.0 in D1: `MountPoint.Wait` unmounts,
  then `VFS.Shutdown` cancels the cache), so homedrive polls the write-back
  queue and the metadata itself (`FlushUploads`, #309) rather than calling `VFS.WaitForWriters`:
  that one also waits on read-only opens and dumps the whole cache, file names
  included, into the journal on timeout. On
  `EBUSY` (a file still open) it falls back to a **lazy unmount**
  (`fusermount3 -u -z`, about 1 s) and waits up to 5 s for the FUSE loop. The
  worst case is about 41 s, inside `TimeoutStopSec=45`; if you raise
  `flush_timeout`, raise `TimeoutStopSec` to at least `flush_timeout` + 15 s.
  A file held open read-only does not delay the flush (it
  logs "files held open, nothing to upload", and the unmount goes lazy). A file
  open for write does, up to the timeout; past it the file may upload stale
  bytes later (#314). Dirty items not uploaded by then **stay in
  the cache** and rclone re-queues them at the next start.
- **After a crash or SIGKILL** the kernel keeps a dead FUSE mount, and the
  start-up checks refuse it. D3.1 (#274) recovers it at start-up: when the mount
  point answers `ENOTCONN` and `/proc/self/mountinfo` shows type `fuse.rclone`, it
  runs `fusermount3 -u -z` and checks again. Until it lands, run that command by
  hand.
- **Open files at logout:** GNOME stops applications before
  `graphical-session.target` stops, so normally no handle remains. A process that
  still holds a file gets `ENOTCONN` on its next I/O after the lazy unmount; its
  unsaved data is lost, as with any FUSE filesystem going away. Data it already
  wrote is in the cache and uploads at the next start.
- **Suspend:** no unmount. The risk is the kernel freezer: a task blocked in a FUSE
  request can make freezing fail if the FUSE daemon is frozen first. Whether
  systemd 259's user-session freezing interacts badly with a FUSE daemon in the
  same user session is **not established** (no suspend was tried during this
  study). Mitigation if it does: a logind delay lock taken in-process by the
  daemon (D3.4, built only if the evidence calls for it; a `systemd-inhibit`
  wrapper in `ExecStart` is rejected). The decision rule is in
  [desktop-session.md](desktop-session.md) 6.7 and the live measurement
  (D3.3) in [desktop-session-checklist.md](desktop-session-checklist.md); the
  result will be recorded here.
- **Resume without network:** cached files keep working, uncached access returns
  `EIO` after the bounded timeouts (8.4).
- **Resume with network:** the token is refreshed on the first call, Drive change
  polling resumes from its page token.

### 9.4 Desktop integration (optional, later)

A Nautilus emblem or a `gio` attribute for pinned/cached state needs a Nautilus
extension (Python, GObject). Not proposed for the first phases.

## 10. Coexistence with NAS mode on the same host

| | NAS mode (live today) | Desktop mode |
|---|---|---|
| Unit | `homedrive.service`, `WantedBy=default.target`, lingering | `homedrive-desktop.service`, `WantedBy=graphical-session.target` |
| Config | `~/.config/homedrive/config.yaml` | `~/.config/homedrive/desktop.yaml` |
| State | NAS state dir | `$XDG_STATE_HOME/home-drive/` |
| Cache | none | `$XDG_CACHE_HOME/home-drive/` (section 8.3) |
| Local path | `local_root` (`~/gdrive`) | mount point, e.g. `~/HomeDrive` |
| Runtime dir | none | `$XDG_RUNTIME_DIR/home-drive/` (mode 0700, created by the agent, no `RuntimeDirectory=`) |
| HTTP | 6090 | Unix socket `<runtime_dir>/control.sock` (no TCP) |
| MQTT | `homedrive/<host>/<user>/` | `homedrive/<host>/<user>/desktop/` |

Rules the desktop binary enforces at startup:

- The mount point must not be, contain, or sit inside any NAS-mode `local_root`
  it can find in `~/.config/homedrive/config.yaml`.
- **`rclone.conf` is a shared writer.** Both processes refresh the OAuth token and
  rclone writes the refreshed token back to the file. Two writers to one
  `rclone.conf` is a race that NAS mode has never had. **Decided (2026-11-15/21):**
  the token store is private to homedrive and never shared between two running
  processes. Desktop mode owns the default location,
  `$XDG_CONFIG_HOME/homedrive/rclone.conf` (file `0600`, created by a one-off
  `rclone config --config <that path>` run); any other instance (the development
  NAS-mode instance on this host) must name a different file with an explicit
  `rclone_config:`. At startup each mode takes an exclusive, non-blocking `flock`
  on `<token file>.lock` and refuses to start if another process holds it;
  desktop mode additionally refuses when the token path equals the
  `rclone_config` of the NAS-mode config it reads (that covers instances
  started by an older binary that takes no lock). The default path is this
  design's reading of "private to homedrive" (rclone's own default,
  `~/.config/rclone/rclone.conf`, is shared with the `rclone` CLI); the
  maintainer may name another. Longer term, #86 removes `rclone.conf`.
- **Overlap in Drive.** If desktop mode mounts the Drive root and NAS mode syncs
  `gdrive:Brain`, `Brain` is reachable both ways on one host: an edit through the
  mount is pulled into `~/gdrive` by the NAS agent within its poll interval,
  and vice versa. That is correct but doubles disk use for `Brain`. Excluding the
  NAS mode's remote from the mount is an option.

- **The D0 `rclone mount` unit shares the mount point, the token file and the
  default cache dir (`%C/home-drive`)** with `homedrive mount`. D0 takes no token
  lock, and its `vfs.New` re-queues dirty items of an existing cache before the
  mount fails. `homedrive-desktop-rclone.service` therefore has an
  `ExecCondition=` that skips it when `%C/home-drive/.homedrive-cache.json`
  exists. `homedrive mount` itself refuses an unmarked, non-empty cache dir, so
  a D0 cache is moved aside when switching (desktop-session.md 6.6).

**Decided (2026-11-15):** on this host desktop mode is the main agent and runs
**beside** the development NAS-mode instance, which keeps its own config,
state, `local_root` and (explicit) token file.

## 11. Phases (accepted 2026-11-21, one sub-issue of #147 each)

Numbered `D0`–`D5` to avoid colliding with the Dropbox proposal (#137, phases
17–22). Each phase is one PR. The Nautilus extension (#153) comes after D1 and
D5.

- **D0: supported `rclone mount` unit + docs (O0).** `homedrive/linux/
  homedrive-desktop-rclone.service` (session-bound, flags from section 3), a docs
  page with the trial's findings and known limits. No Go. About 150 lines.
  Useful alone; the baseline for everything below.
- **D1: desktop mode skeleton.** `homedrive mount` subcommand (option b), config, `vfs` + `mount2`, signal handling and flush-then-
  unmount, `Type=notify`. Token-file lock and mount-point/cache-dir checks
  (sections 8.8 and 10). Re-run the section 3 matrix on `mount2`, including
  dirty re-upload after restart and GNOME Files' "Move to Trash". Allow-list
  CI grep per section 6; NAS-mode arm64 RSS and start-up recorded before and
  after (section 7).
- **D2: `GuardFs` + bounded timeouts (#177, epic #252, built).** `boundedFs`
  bounds every remote call (deadlines, breaker): `EIO` within seconds when
  Drive is unreachable (no offline mode, section 8.4); `drive.reachable`,
  `IssueTable`, the `ChangeNotify` tee and deletion records for the Nautilus
  extension (nautilus-extension.md Q13); the `.Trash-*` guard (8.8). Tests use
  fake `fs.Fs` values and rclone's real VFS over a hanging fake (no Google
  calls, per `homedrive-test-mocks`). Design: desktop-guardfs.md; the
  measurement against real Drive (M1) is still to do.
- **D3: session unit, suspend/resume** (#178, children in desktop-session.md 12):
  D3.1 stale-mount recovery at start-up (#274); D3.2 the unit, packaging, docs
  and the D0 guard (#275); D3.3 measured logout and suspend/resume on the desktop
  host, by the maintainer; D3.4 a logind sleep delay lock, only if D3.3 shows a
  freezer problem.
- **D4: conflicts.** Journal fingerprints, `newer_wins` with `.old.<N>` in
  `GuardFs`, events. Mandatory tests mirroring PLAN.md §16.3's conflict cases.
- **D5: pinning + observability.** Pinner, pin API and persistence, 80% rule,
  MQTT entities and HA discovery under the `desktop/` base. Upstream rclone
  keep-set patch (O2) proposed in parallel; adopted only if merged upstream.

Rough size: D1–D5 about 2,000–2,500 lines including tests, five PRs. D0 alone is
one small PR.

## 12. Decisions and open questions

Answered by the maintainer on 2026-11-15:

- **Binary shape (was Q2):** (b), single executable with two modes (section 7).
- **Size budgets (was Q3):** no size limit; must run on a Raspberry Pi 3B+
  alongside other workloads (#149).
- **Touch (was Q4):** LRU by open/read/write is enough.
- **Default cap (was Q9, part):** 25% of the cache filesystem (256 GiB here).
- **Offline (was Q10):** none; a desktop is always online, `EIO` for uncached
  content when Drive is unreachable (section 8.4).
- **Which host made the `.old.1` copies (was Q11):** the NAS agent, a newer_wins
  false positive tracked in #146; desktop mode does not cause it.
- **Alerting:** homedrive only publishes over MQTT; home-automation does any
  alerting.

Answered on 2026-11-15 (second round):

- **Pinning guarantee:** best effort is acceptable (O1: pinned set within 80% of
  the cap, re-warmed after changes). The upstream keep-set patch (O2) is not
  needed: neither pinning nor eviction requires it.
- **This host:** the homedrive agent running here is a **development instance**,
  kept for testing parts of the system; the production agent is on the NAS, in
  NAS mode. Desktop mode is the main agent on this host and runs beside the
  development instance.
- **rclone.conf:** the token store must be private to homedrive, hidden, and
  never shared between two processes. Desktop mode (the main agent on a
  desktop) owns the default location; a development instance must be pointed at
  a different, explicitly configured path. Startup refuses to share one file
  with another running instance. Longer term, #86 (homedrive holds the OAuth
  token itself, no `rclone.conf`) is the intended end state.
- **Conflict side:** both versions on Drive is accepted, **provided it cannot
  create conflict chains**: never conflict on a file that is itself a
  `.old.<N>` copy, apply the suffix collapse of #66, take `.old.<N>` numbers
  that are free on both the cache and Drive (as fixed for NAS mode in #151),
  and only declare a conflict when both sides changed since the journal
  fingerprint.
- **Defaults:** mount point `~/HomeDrive`, 5 GiB minimum free space.

Answered on 2026-11-21:

- **Go/no-go and depth (was Q1):** **O1**, desktop mode in homedrive, phases
  D0-D5 of section 11, single executable (`homedrive mount`). Constraint
  restated with it: NAS mode must not get heavier **at runtime**; D1 records
  NAS-mode arm64 RSS and start-up before and after.

Answered by measurement on 2026-12-06 (#254, built in #262):

- **`.Trash-<uid>` on the mount (was "settled by default"):** GLib creates it on
  the mount and `x-gvfs-notrash` cannot prevent it, so `GuardFs` hides and
  refuses it (section 8.8).

No question is open. Points this design settles by default and the maintainer
may still overrule: the token file default path (section 10), the absence of
a mass-deletion guard on the mount (section 8.8), and the breaker that bends
"no connectivity probe" (section 8.4; desktop-guardfs.md section 13, Q2).
