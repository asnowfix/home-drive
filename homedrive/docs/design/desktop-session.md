# Desktop mode D3: session-bound user unit, logout, suspend/resume (design)

Status: **proposed, reviewed** (2026-12-05). Issue #178, epic #147. Parent
design: `homedrive/docs/design/desktop-mode.md` (sections 9, 10 and 11). D3 is
built after D2 (#177, bounded timeouts) and D4 (#179, conflicts). The live
checklist (child D3.3) is in `desktop-session-checklist.md`, next to this file.

There is no `docs/architecture/ARCHITECTURE.md`. The references are
`AGENTS.md`, `homedrive/PLAN.md`, the desktop design documents and the code on
`campaign/153-nautilus`. In this document, **verified** means read in that code
or in the rclone v1.76.0 and go-fuse v2.11.0 sources in the module cache.
**Inferred** and **not established** mean it was not.

## 1. The ask

Ship `homedrive/linux/homedrive-desktop.service`, a systemd **user** unit that
runs `homedrive mount` while a graphical session is up and stops it at logout.
D3 also covers:

- documenting an XDG autostart fallback;
- deciding the packaging and writing the user docs;
- measuring logout and suspend/resume on the desktop host, which includes the
  open question of desktop-mode.md 9.3: does the session freezer interact badly
  with a FUSE daemon?

## 2. Goals and non-goals

**Goals**

- **G1.** The mount comes up when a `graphical-session.target` session starts
  and goes away at logout. It never mounts without a session, with or without
  linger, and it retries on its own after a crash.
- **G2.** Logout keeps D1's promise: queued uploads are flushed within a bound,
  the unmount is clean or lazy, nothing is lost, and anything still dirty
  uploads at the next start.
- **G3.** A crash or SIGKILL never leaves the unit restart-looping on a dead
  mount point.
- **G4.** The NAS-mode units, `postinst.sh` and the development NAS-mode
  instance on the desktop host do not change.
- **G5.** The maintainer measures logout and suspend/resume with the checklist,
  and the result decides whether a sleep inhibitor is built.

**Non-goals**

- **Adopting a D0 cache.** A D0 cache has no homedrive marker, so it is moved
  aside instead (6.6). Adopting it would save a re-download, but it needs a new
  path around a safety check.
- **A Makefile target.** The docs give four commands.
- **`systemctl --global enable` at install.** It would start a mount for every
  user on the machine, including users without a token.
- **Unmount on suspend.** See A4.
- **Reboot while logged in and login without network.** Both are optional
  checklist items only.
- **`Slice=session.slice`.** Nothing measured asks for it.

## 3. Quality drivers

These add to desktop-mode.md's own drivers (fail fast, bounded resources, NAS
mode unaffected):

1. **Clean logout within the stop budget.** With up to 30 s of pending uploads
   and a file held open, the agent flushes, unmounts (lazily if needed) and
   exits before `TimeoutStopSec=45`, so systemd never needs SIGKILL.
2. **Self-recovery.** After a crash or SIGKILL, the next start mounts again
   within one `RestartSec`, without a manual `fusermount3 -u`.
3. **Suspend safety.** `systemctl suspend` with a FUSE read in flight sleeps,
   and the mount works after resume. Without network after resume:
   - uncached access returns `EIO` within D2's bound;
   - dirty files upload once the network returns.
4. **No NAS regression.** A NAS that installs the new `.deb` with `dpkg -i`
   gains one inert file and nothing else: no process, no dependency, no
   changed unit.

## 4. What exists today (verified in code)

| Fact | Where |
|---|---|
| `homedrive mount` handles SIGTERM and SIGINT through `signal.NotifyContext`, and a clean stop exits 0. | `cmd/homedrive/mount.go` |
| homedrive is the only sd_notify sender, because it calls `MountPoint.Mount` rather than rclone's cobra command. It sends `READY=1` after the mount **and** the control socket are up. | `internal/desktop/notify.go`, `run.go` |
| On SIGTERM, `serve` runs in this order: 1. `ctl.stop` (pinner ≤ 2 s, then control server ≤ 2 s); 2. `Shutdown`, which sends **`STOPPING=1` only then**; 3. the flush wait, bounded by `shutdown.flush_timeout` (default **30 s**) and only while an item is dirty: queued or uploading, or marked `Dirty` in the cache metadata, which includes a file open for write (`FlushUploads`, #309); 4. `Unmount`; 5. on EBUSY, `fusermount3 -u -z`; 6. a wait of ≤ 5 s for the FUSE loop; 7. `VFS.Shutdown`. | `run.go`, `shutdown.go`, `control.go`, `pins/service.go` |
| rclone counts an item as in use when it is **open or dirty** (`item.opens != 0 \|\| item.info.Dirty`), and `VFS.WaitForWriters` waits on that count, then logs `vfs.cache.Dump()` (file names, plain text) on timeout. homedrive does not call it: `FlushUploads` polls `VFS.Stats()` (`uploadsQueued`, `uploadsInProgress`), the items marked `Dirty` in the cache metadata (`cacheprobe`; rclone saves `Dirty` at the first write, so an open writer shows up there and not in the queue), and `VFS.Busy()`. A read-only open costs no wait and nothing unstructured reaches the journal (#309). | rclone `vfs/vfscache/item.go:173`, `vfs/vfs.go` |
| An external unmount triggers a flush, an exit with `ErrMountEnded` (non-zero), and a remount by `Restart=on-failure`. | `run.go` `serve` |
| The start-up checks run before anything is mounted. A mount point that answers **ENOTCONN** (a stale FUSE mount) is refused with a `fusermount3 -u -z` hint, and the error does not wrap ENOTCONN. | `run.go` `startupChecks`, `checks_mount.go` |
| The runtime dir is `$XDG_RUNTIME_DIR/home-drive`, else `<state dir>/run`, created with `MkdirAll(0700)`. `control.Prepare` refuses `mode & 0077 != 0` and socket paths over 107 bytes, and takes a discovery lock. | `paths.go`, `control/runtime.go` |
| The token file is `$XDG_CONFIG_HOME/homedrive/rclone.conf`. The agent takes an exclusive `flock` on it and refuses to start when it is NAS mode's `rclone_config`. | `paths.go`, `run.go` |
| `fusermount3` exits once it has passed the fd back, so no helper process stays in the cgroup. The filesystem type is `fuse.rclone`. | go-fuse `fuse/mount_linux.go:121-167`, rclone `cmd/mount2/mount.go:30` |
| `homedrive mount` has no D-Bus code. | grep |
| The `.deb` ships `/usr/bin/homedrive` and the **system** template `homedrive@.service`. The user unit `homedrive.service` comes only from `make install-user`. `postinst.sh` reloads the system manager and, since #304, `try-restart`s the running units (system and, per running user manager, the desktop unit); it never enables or starts one. | `.goreleaser.yml`, `Makefile`, `linux/postinst.sh` |
| D0's unit uses the same default cache dir (`%C/home-drive`), token file and mount point. rclone takes no token lock. `mountlib.MountPoint.Mount` calls `vfs.New`, which opens the cache and **re-queues dirty items**, *before* `MountFn` fails on a busy mount point. | `linux/homedrive-desktop-rclone.service`, rclone `cmd/mountlib/mount.go:398-408` |
| `CheckCacheDir` refuses a non-empty cache dir that has no `.homedrive-cache.json` marker. | `checks_cache.go` |

## 5. Fit

**The unit fits the existing code as written.** D1's shutdown path and
`Type=notify` need no change (6.2). Three increments remain:

- **D3.1 (Go, small).** After a crash or SIGKILL, the kernel keeps a dead FUSE
  mount. `CheckMountPoint` refuses it, so `Restart=on-failure` loops for ever
  and the next login fails the same way.
- **In D3.2 (unit only).** D0's unit needs an `ExecCondition=` guard. Started
  after D3 has used the cache, rclone would otherwise re-queue D3's dirty items
  and upload them without D4's conflict check (6.6).
- **D3.4 (conditional).** A logind sleep delay lock, built only if the
  checklist shows a freezer problem (6.7).

## 6. Proposed design

### 6.1 The unit

```ini
# homedrive desktop mode (`homedrive mount`), bound to the graphical session.
# Design: homedrive/docs/design/desktop-session.md  Docs: homedrive/docs/desktop-mount.md
# USER unit, shipped disabled in /usr/lib/systemd/user/ by the homedrive .deb.
# Enable per user, from inside the graphical session:
#   systemctl --user enable --now homedrive-desktop.service
# Never WantedBy=default.target: with linger it would mount at boot, without a session.
[Unit]
Description=homedrive desktop mode (Google Drive on demand)
Documentation=https://github.com/asnowfix/home-drive/blob/main/homedrive/docs/desktop-mount.md
PartOf=graphical-session.target
After=graphical-session.target
Requisite=graphical-session.target
# Never give up restarting (#88); RestartSteps= below spaces the retries out.
StartLimitIntervalSec=0

[Service]
# homedrive sends READY=1 once the mount and the control socket are up, and
# STOPPING=1 when the flush starts, after the control socket has closed
# (internal/desktop/notify.go, run.go).
Type=notify
# /usr/bin from the .deb. A checkout install overrides this in a drop-in
# (homedrive/docs/desktop-mount.md).
ExecStart=/usr/bin/homedrive mount
# No ExecStop=: SIGTERM closes the control socket, flushes uploads
# (shutdown.flush_timeout, default 30 s) and unmounts, lazily if a file is
# still open. Worst case is about flush_timeout + 11 s, so keep TimeoutStopSec
# above that.
TimeoutStopSec=45
Restart=on-failure
RestartSec=10
RestartSteps=4
RestartMaxDelaySec=120
# No hardening directives, on purpose. fusermount3 is setuid: NoNewPrivileges=
# breaks it, and in a user manager SystemCallFilter=, RestrictNamespaces=,
# MemoryDenyWriteExecute= and similar imply NoNewPrivileges=. If the
# Protect*/Private* set ever took effect, it would hide the mount in a private
# namespace. No RuntimeDirectory=: homedrive creates $XDG_RUNTIME_DIR/home-drive
# itself (mode 0700) and refuses a looser mode.

[Install]
WantedBy=graphical-session.target
```

How this differs from the desktop-mode.md 9.1 sketch:

- `ExecStart` is `/usr/bin` instead of `%h/.local/bin`, to match the package
  that ships the unit (6.5).
- `StartLimitIntervalSec=0` is added, as in every homedrive unit (#88).
- `RestartSec` is 10 s, rising to 120 s, instead of a flat 10 s. A short
  outage stays short, and a permanent failure such as a bad token makes about
  30 OAuth attempts an hour instead of 360. (The NAS uses a flat 60 s for the
  same reason.) `RestartSteps=` needs systemd 254 or later; the host runs 259,
  and older managers ignore the key with a warning.
- The `Type=notify` comment changes: homedrive notifies, not mountlib.

### 6.2 Directives checked against the code

- **`Type=notify`.**
  - `ExecStart` execs homedrive directly, so the main PID is the sender and the
    default `NotifyAccess=main` accepts it.
  - `READY=1` comes after the control socket listens, so `systemctl start`
    returns only when `homedrive ctl desktop` and the Nautilus extension can
    reach the agent.
  - The default `TimeoutStartSec` (90 s) covers a slow start. D2 should make a
    start without network fail in seconds (**inferred**; D2 is not merged),
    and the restart then retries.
- **Stop budget, `TimeoutStopSec=45`.** Before `STOPPING=1` (sent once the
  control socket has closed):
  - pinner: up to 2 s;
  - control server: up to 2 s.

  After `STOPPING=1`:
  - flush: 30 s, only while an item is dirty (queued, uploading, or open for write);
  - unmount: about 1 s;
  - lazy unmount: about 1 s;
  - FUSE loop wait: up to 5 s;
  - `VFS.Shutdown`: not bounded, expected fast.

  The worst case is about 41 s (a dirty item that never uploads). A file
  held open at logout no longer waits for the flush (#309); it takes the lazy
  path:
  1. The flush sees nothing dirty and returns at once.
  2. The unmount fails with EBUSY.
  3. The lazy unmount succeeds.
  4. The FUSE loop may not end within its 5 s wait.

  Expect up to about 6 s in that case; checklist test C measures it. The docs say: if you
  raise `shutdown.flush_timeout`, raise `TimeoutStopSec` to at least
  flush_timeout + 15 s with a drop-in.
- **Runtime dir and socket.** `/run/user/<uid>/home-drive/control.sock` is 38
  to 44 bytes, under the 107-byte limit. There is **no `RuntimeDirectory=`**:
  - systemd's default mode for it, 0755, fails `control.Prepare`;
  - systemd removes the dir at stop, and with it `desktop.json`, which the
    Nautilus extension reads to show "agent not running";
  - the code already creates the dir and checks it.
- **Environment.** The user manager gives `HOME`, `XDG_RUNTIME_DIR` and a
  system `PATH`. `PATH` contains `/usr/bin/fusermount3`, and go-fuse also falls
  back to `/bin`. homedrive needs nothing else and uses no D-Bus. If D3.4 is
  built, it talks to logind on the **system** bus.

  `XDG_CONFIG_HOME`, `XDG_CACHE_HOME` and `XDG_STATE_HOME` reach the unit only
  from `~/.config/environment.d/` or from the session's environment import; a
  value set in `~/.bashrc` does not. The docs say to set them there or to name
  the paths in `desktop.yaml`, so that a shell-started and a unit-started
  agent resolve the same dirs.
- **Hardening.** None:
  - `NoNewPrivileges=true`, which the NAS user unit sets, stops the kernel
    from honouring `fusermount3`'s setuid bit. Mount, unmount and lazy unmount
    would all fail. That is the documented semantics of `no_new_privs`; it was
    not measured here.
  - systemd.exec(5) says that in user mode `SystemCallFilter=`,
    `SystemCallArchitectures=`, `RestrictNamespaces=`,
    `MemoryDenyWriteExecute=`, `LockPersonality=`, `RestrictRealtime=` and
    `RestrictAddressFamilies=` imply `NoNewPrivileges=yes`.
  - The Protect*/Private* set has no effect in a systemd 259 user manager
    (#124). If it ever took effect, the mount would land in a private
    namespace that Nautilus cannot see.
  - The homedrive-systemd skill gets a "desktop user unit" section saying
    this.
- **`LimitNOFILE`.** Not needed. Go (since 1.19) raises the soft limit to the
  hard limit, which is 524288 on Ubuntu (**inferred**, not read on the host).
- **`KillMode`.** The default fits, because no helper stays in the cgroup.
  Checklist step S9 records `systemd-cgls` to confirm.

### 6.3 Stale-mount recovery at start-up (child D3.1)

**Contract.** In `startupChecks`, after the token lock is held, when
`CheckMountPoint` fails with an error that wraps `syscall.ENOTCONN`:

1. Canonicalise the mount point with the existing `resolveMountPoint`
   (`EvalSymlinks` of the parent plus the base name), because mountinfo shows
   resolved paths.
2. Read `/proc/self/mountinfo` and take the **last** entry whose mount point
   (field 5, octal escapes such as `\040` decoded) equals that path. The last
   entry is the topmost mount, if mounts are stacked. Go on only if its
   filesystem type (the first field after ` - `) is **`fuse.rclone`**, the
   type of both a `homedrive mount` and a D0 `rclone mount`.
3. **Stat the path again right before acting**, and go on only if it still
   answers ENOTCONN. Something could have mounted a live filesystem there in
   between.
4. Run `fusermount3 -u -z <path>`, falling back to `fusermount`, with the same
   lookup as `rcloneMount.LazyUnmount`.
5. Log at Warn: `"recovered a stale FUSE mount left by a dead process"`, with
   `op=startup` and `path`.
6. Run `CheckMountPoint` again.

In every other case (another fstype, no mountinfo entry, ENOTCONN gone, or
`fusermount3` failing), return today's `ErrMountPointMounted` error unchanged.

**Seams.**

- New `internal/desktop/stale_linux.go` with
  `recoverStaleMount(path string, mountinfo io.Reader, stat func(string) error, unmount func(string) error) (bool, error)`.
- `stale_other.go` always returns false.
- `Deps.RecoverStale func(path string) (bool, error)`; nil selects the real
  function, the same pattern as `IsMount`.
- `checks_mount.go` wraps ENOTCONN with `%w` (a one-line change) so that the
  caller can test for it with `errors.Is`.

**Safety.** ENOTCONN only comes from a FUSE mount whose daemon is gone, and
the fstype check keeps every other FUSE filesystem away. A lazy unmount of a
dead mount loses nothing: dirty items are on disk and re-upload at the next
start (D1).

**Size.** About 90 lines of code and 110 lines of table-driven tests:

- mountinfo with escapes;
- stacked entries;
- a wrong fstype;
- a missing entry;
- ENOTCONN gone at the re-stat;
- an unmount failure;
- the wiring, through a fake `RecoverStale`.

### 6.4 XDG autostart fallback (documented only)

This is for desktops without `graphical-session.target`. The docs page gives:

```ini
# ~/.config/autostart/homedrive-desktop.desktop
[Desktop Entry]
Type=Application
Name=HomeDrive
Comment=Google Drive on demand (homedrive desktop mode)
Exec=/usr/bin/homedrive mount
NoDisplay=true
X-GNOME-HiddenUnderSystemd=true
```

`X-GNOME-HiddenUnderSystemd=true` makes `systemd-xdg-autostart-generator` and a
systemd-managed gnome-session skip the entry. Installing both the file and the
unit therefore cannot start two agents. This is per
systemd-xdg-autostart-generator(8) and was **not tested**; checklist item I3
tests it.

The fallback's limits:

- no restart;
- no stop timeout;
- the stop signal at logout depends on the desktop. A SIGHUP would kill the
  agent without a flush, because only SIGTERM and SIGINT are handled (**not
  established**).

### 6.5 Packaging

**Decision (K1):** the existing `homedrive` `.deb` ships the unit
**disabled** and gains `Recommends: fuse3`.

```yaml
# .goreleaser.yml, nfpm entry "homedrive"
    recommends:
      - fuse3
    contents:
      # ... existing entries unchanged ...
      - src: homedrive/linux/homedrive-desktop.service
        dst: /usr/lib/systemd/user/homedrive-desktop.service
        file_info:
          mode: 0644
```

- **Not `type: config`.** Files under `/usr` are not conffiles, and users
  override the unit with `systemctl --user edit`.
- **`postinst.sh` does not enable or start the unit.** The docs tell users to
  run `systemctl --user daemon-reload` after install. Since #304 it does
  `try-restart` the unit in each running user manager (see
  `desktop-mode.md` D3), so an upgrade is not left on the old binary; this
  was originally never automatic because the restart drops the mount for a
  few seconds.
- **On a NAS installed with `dpkg -i`** (today's procedure), Recommends are
  ignored. The NAS gains one inert file that is not enabled, has no
  `graphical-session.target`, and fails at once on `Requisite=` if someone
  enables it.
- **On a NAS installed with `apt install ./homedrive_*.deb`**, apt installs
  `fuse3` unless `--no-install-recommends` is given. That adds one setuid
  binary. In addition, Debian's `fuse3` conflicts with the old `fuse` 2.x
  package (relation reported in review, not re-checked here), so apt on a NAS
  that has `fuse` 2.x would want to replace it. That is the cost of K1.

### 6.6 Coexistence and switching from D0

| | Dev NAS-mode instance | D0 `rclone mount` unit | D3 unit |
|---|---|---|---|
| Unit | `homedrive.service` (`default.target`) | `homedrive-desktop-rclone.service` | `homedrive-desktop.service` |
| Token | own explicit `rclone_config` (enforced) | `%E/homedrive/rclone.conf`, no lock | same file, with `flock` |
| Cache | none | `%C/home-drive`, no marker | same dir, with marker |
| Runtime / ports | HTTP 6090 (or configured) | none | `/run/user/<uid>/home-drive/`, no TCP |
| Mount point | `local_root` (not a mount) | `~/HomeDrive` | `~/HomeDrive` |

The unit needs nothing for the dev instance. The binary's start-up checks
already enforce mount overlap and token separation.

**D0 and D3 must not both run.**

- **D3 starting second** fails safely: its start-up checks (token lock, mount
  point, cache marker) refuse before anything is opened.
- **D0 starting second** is not safe. `vfs.New` opens D3's cache and
  re-queues its dirty items *before* rclone notices that the mount point is
  busy. They could then be uploaded without D4's conflict check, and D0 would
  repeat this at every restart (every 60 s).

D3.2 therefore adds to the D0 unit:

```ini
# Never open a cache that `homedrive mount` owns: rclone's vfs.New would re-queue its
# dirty items before the mount fails, and upload them without homedrive's conflict check.
ExecCondition=/bin/sh -c 'test ! -e "%C/home-drive/.homedrive-cache.json"'
```

`ExecCondition=` rather than `ExecStartPre=`: an exit code of 1 *skips* the
unit without marking it failed, so `Restart=` does not loop (systemd.service(5)).
D0's cache dir is hard-coded as `%C/home-drive` in its `ExecStart`, so the
guard matches what D0 would open.

**Switching from D0** (on the docs page; the user runs these steps):

1. Wait until `grep -rlE '"Dirty": true' "${XDG_CACHE_HOME:-$HOME/.cache}/home-drive/vfsMeta"`
   prints nothing. Verified: rclone writes metadata with
   `json.Encoder.SetIndent("", "\t")`.
2. `systemctl --user disable --now homedrive-desktop-rclone.service`.
3. Move the unmarked cache aside: `mv "${XDG_CACHE_HOME:-$HOME/.cache}/home-drive" "${XDG_CACHE_HOME:-$HOME/.cache}/home-drive.d0"`.
   Alternatively, set `cache.dir` in `desktop.yaml`.
4. Keep `~/.config/homedrive/rclone.conf`: it is already the default
   `token_file`.
5. From a terminal inside the graphical session (`Requisite=` refuses a start
   from SSH), run:
   `systemctl --user daemon-reload && systemctl --user enable --now homedrive-desktop.service`.

### 6.7 Suspend and resume

**Not established:**

- whether systemd 259 on Ubuntu 26.04 freezes `user.slice` before sleep
  (`SYSTEMD_SLEEP_FREEZE_USER_SESSIONS`);
- whether kernel 7.0 can freeze a task blocked in a FUSE request whose daemon
  is already frozen. If it cannot, suspend aborts after the 20 s freezer
  timeout.

**Recommendation: build nothing in advance.** Run the checklist; S0 ("do
nothing") stays unless test G fails.

**Evidence rule** (checklist tests E–H; G1–G3 have a read in flight, G4 freezes
the agent first, deterministically). A run only counts if `kill -0` showed
`cat` still running and the `wchan` showed a FUSE wait. "Slept" means the
kernel's `PM: suspend entry` and `PM: suspend exit` are as far apart as the
wait.

| Observation | Classification |
|---|---|
| **G4 sleeps, the mount works after thaw** | The kernel freezes FUSE waiters even when the daemon is frozen first. **S0, closed.** |
| G1–G3 sleep, no kernel freeze failure, mount alive | S0. |
| systemd logs a failure to freeze `user.slice`, but the kernel suspend entry/exit is present and the mount is alive | S0. The session freeze failed and was skipped. Record it as known log noise in the docs. |
| Any of E, F, G1–G3 aborts or hangs the suspend, delays it by 20 s or more (`Freezing ... failed`, `refusing to freeze`), or leaves the mount dead | **Build D3.4**, then rerun G1–G3. If they still fail, document a known limit and bring A4 back to the maintainer. |
| G4 fails but G1–G3 pass | The risk is real but depends on freeze order. The maintainer decides between S0 with a documented limit and D3.4. D3.4 cannot fix G4 itself: a frozen agent cannot release a lock. |

**D3.4 (stub, conditional).** An in-process logind delay lock:

- `Inhibit("sleep", ..., "delay")` on the system bus;
- on `PrepareForSleep(true)`: quiesce `GuardFs` (a switch D2 must expose),
  cancel in-flight remote reads, flush within `InhibitDelayMaxUSec` − 1 s, and
  release;
- on `PrepareForSleep(false)`: take a new lock.

Cost: about 300 lines and a new `github.com/godbus/dbus/v5` dependency (arm64
size not measured). It adds up to about 4 s to a suspend while uploads are
pending, and nothing when idle. It only narrows the window, so its value is
proven by rerunning G.

A `systemd-inhibit` wrapper in `ExecStart` is rejected: the lock is never
released early, so every suspend waits the full `InhibitDelayMaxSec`, nothing
is flushed, and `Type=notify` needs `NotifyAccess=all`.

## 7. Alternatives considered

- **A1. K2: a separate `homedrive-desktop` package** that depends on
  `homedrive` and `fuse3` and carries the unit, like `homedrive-nautilus`.
  - *For:* a NAS gets nothing new, and `apt` on a NAS can never pull `fuse3`
    or displace `fuse` 2.x.
  - *Against:* one more nfpm entry, artifact and install step for one 40-line
    file, while the NAS is installed with `dpkg -i` and desktop-mode.md §7
    (accepted) already planned `Recommends: fuse3`. Choose it if the NAS
    package must stay byte-identical in behaviour.
- **A2. K3: ship nothing, copy the unit from the repo.**
  - *For:* no packaging risk.
  - *Against:* `.deb` users get no unit that matches `/usr/bin`, and upgrades
    never refresh it.
- **A3. Stale cleanup in the unit (`ExecStartPre=`, as in D0).**
  - *For:* no Go, and D0 already proves it.
  - *Against:* the unit cannot read `desktop.yaml`, so it only covers
    `%h/HomeDrive`, and the autostart fallback gets nothing. D3.1 covers
    every path and every launcher.
- **A4. Unmount at suspend.**
  - *For:* removes FUSE from the freezer question entirely.
  - *Against:* breaks every open file at every suspend, and needs a system
    sleep hook.
- **A5. `Conflicts=homedrive-desktop-rclone.service`.**
  - *For:* turns a misconfiguration into a clean switch.
  - *Against:* both units are pulled in by `graphical-session.target`, and how
    systemd resolves two conflicting `Wants=` jobs in the login transaction is
    **not established**. The D0 `ExecCondition=` guard (6.6) and D3's own
    start-up checks already cover both orders.
- **A6. `RuntimeDirectory=` with `Mode=0700` and `Preserve=yes`.**
  - *For:* systemd owns the dir.
  - *Against:* it duplicates checked code, and any slip (0755 by default, or
    the dir removed at stop) breaks start-up or the extension.

## 8. Consequences

**Better.**

- The agent follows the session.
- A crash recovers by itself.
- Logout flushes uploads, which D0 never did.
- A D0 unit can no longer feed D3's dirty items to rclone.
- `.deb` users get the unit and the FUSE helper in one install.

**Worse.**

- A file held open at logout makes the unmount fall back to a lazy unmount
  (#309 made the flush wait only for dirty items, so it no longer costs the
  30 s flush).
- `apt install` on a NAS pulls `fuse3`.
- The desktop unit has no hardening.

**Harder to change later.**

- The unit name and path become part of the package interface, through user
  drop-ins and `enable` symlinks.
- Once installed, `fuse3` stays installed, even if the Recommends is dropped.

## 9. Cross-cutting concerns

- **Security.**
  - The unit has no hardening (6.2).
  - Token, cache and state permissions are D1's, unchanged.
  - The `.deb` adds no setuid file; `fuse3` brings `fusermount3`.
  - D3.1 lazily unmounts only a `fuse.rclone` mount that still answers
    ENOTCONN when it is stat'ed again just before acting.
- **Privacy.** Not affected.
- **Observability.**
  - `journalctl --user -u homedrive-desktop`.
  - Existing lines: `"unmounted"` (with `lazy` and `flush_timed_out`),
    `"mount is busy, falling back to lazy unmount"`, and
    `"uploads still pending at flush timeout ..."`.
  - D3.1 adds one Warn line.
  - The D0 guard shows as "skipped" in `systemctl --user status`.
- **Failure modes.**
  - Bad token, non-empty mount point, cache on the wrong disk: exit 1 and a
    retry with backoff, every 120 s at most.
  - Stale mount: recovered by D3.1.
  - Stop timeout: SIGKILL, then D3.1 recovers at the next start.
  - No network at start: D2 fails fast, and the agent retries.
- **Rollout.**
  - The unit is opt-in per user.
  - D0 users follow 6.6.
  - Rollback is `systemctl --user disable --now homedrive-desktop.service`.
    Dirty items stay in the cache and upload at the next start.

## 10. Impact on existing conventions

- The NAS user unit and the homedrive-systemd skill use
  `NoNewPrivileges=true`. The desktop unit deliberately drops it, and the
  skill documents why.
- `RestartSec=60` elsewhere; here 10 s rising to 120 s. On the NAS, "no
  `RestartSteps=` (systemd 252)" still holds, because this unit is
  desktop-only.
- It is the first user unit installed by the `.deb`.
- The D0 unit gains its first `ExecCondition=`.

## 11. Confirmation

- **D3.1.** Table-driven tests (6.3), run with `make test` and with
  `orb run -m dev -- go test -race ./homedrive/...`. Checklist test D is the
  live proof.
- **D3.2, in CI** (the `Inspect` step of
  `.github/workflows/homedrive-package.yml`):
  - `dpkg-deb -c dist/homedrive_*.deb` lists
    `./usr/lib/systemd/user/homedrive-desktop.service`;
  - `Recommends` contains `fuse3` and `Depends` does not;
  - on `homedrive/linux/homedrive-desktop.service`,
    `grep -q '^WantedBy=graphical-session.target$'` succeeds;
  - on the same file,
    `! grep -qE '^(WantedBy=default.target|NoNewPrivileges|Protect|Private|SystemCallFilter|RestrictNamespaces|MemoryDenyWriteExecute)'`
    holds;
  - `grep -q '^ExecCondition=.*homedrive-cache.json' homedrive/linux/homedrive-desktop-rclone.service`
    succeeds.
- **D3.2 review questions.**
  - Are `homedrive@.service`, `homedrive.service` or `postinst.sh` in the
    diff? They must not be.
  - Do the docs send checkout users to a drop-in rather than an edit of the
    unit?
- **D3.3.** The results table is attached to #178, together with the S0 or
  D3.4 decision and the evidence line from 6.7 that decided it.

## 12. Child issues (one PR each)

| # | Title | Depends on | Size | Files | Verified by |
|---|---|---|---|---|---|
| D3.1 | Recover a stale `fuse.rclone` mount at start-up | D1 (merged); independent of D2 and D4 | S, about 200 lines with tests | `internal/desktop/stale_linux.go`, `stale_other.go`, `checks_mount.go`, `run.go` | Unit tests; both pipelines of AGENTS.md; checklist test D |
| D3.2 | Session unit, packaging, docs, D0 guard | none (D3.1 for full recovery) | S–M, about 300 lines, mostly docs | `homedrive/linux/homedrive-desktop.service` (new); `homedrive/linux/homedrive-desktop-rclone.service` (`ExecCondition=`); `.goreleaser.yml`; `homedrive-package.yml`; `homedrive/docs/desktop-mount.md` (new: install, token, minimal `desktop.yaml`, start/stop, checkout drop-in, environment.d, switching from D0, autostart fallback, stop budget; links the checklist); `desktop-rclone-mount.md` (pointer and guard); homedrive-systemd skill; README link; desktop-mode.md (section 14) | CI checks of section 11; review questions |
| D3.3 | Live measurement on the desktop host, by the maintainer | D2, D4, D3.1, D3.2 merged | Maintainer session of about 2 h, then a doc PR of about 60 lines that an agent can write from the table | Results go into `desktop-mount.md` ("Measured") and desktop-mode.md 9.3; the checklist moves to `homedrive/docs/` if wanted | Table and decision attached to #178 |
| D3.4 | *Conditional:* logind sleep delay lock | D3.3 failing per 6.7; a quiesce switch in D2's `GuardFs` | M, about 300 lines plus `godbus/dbus/v5` | `internal/desktop/sleep_linux.go`, `sleep_other.go`, `run.go`, `go.mod`, docs | Fake-bus tests; arm64 size delta; checklist G rerun |

D3.1 and D3.2 can proceed in parallel. #178 closes after D3.3 when the outcome
is S0, otherwise after D3.4.

## 13. Decisions

**Recorded in design review (2026-12-05); the maintainer may overrule them.**

| Decision | Alternatives | How to reverse |
|---|---|---|
| Packaging K1: one `.deb`, unit disabled, `Recommends: fuse3` | K2 separate package (A1); K3 docs only (A2) | Move the nfpm entry into a new package |
| Restart 10 s rising to 120 s, `StartLimitIntervalSec=0` | 10 s flat (9.1); 60 s flat (NAS, D0) | Change three values |
| No `Conflicts=` with D0; the D0 `ExecCondition=` guard covers it | `Conflicts=` (A5) | Add one line after testing a login with both units enabled |

**Made by this design:**

| Decision | Alternatives | How to reverse |
|---|---|---|
| No hardening | NAS unit's `NoNewPrivileges=true` | Not while `fusermount3` is used |
| `ExecStart=/usr/bin/homedrive`, drop-in for checkouts | `%h/.local/bin`; `sh -c` through `PATH` (risks a stale `/usr/local/bin` binary, see `postinst.sh`) | Edit one line |
| Stale recovery in Go | `ExecStartPre=` (A3) | Drop D3.1 and add D0's two lines |
| No sleep inhibitor before evidence | Build D3.4 now | Implement D3.4 |
| No `RuntimeDirectory=`, no `AssertPathExists=` for the token (`token_file` is configurable) | A6; D0's assert | Add the directives |

## 14. Open questions

These are for the maintainer and are listed at the top of the checklist:

1. Which scratch Drive folder? It must be outside the dev instance's `remote`
   and outside everything the NAS agent syncs (#146).
2. Copy the desktop token for the test instance, or create a fresh one?
3. Test H: cut the whole host's network (`nmcli networking off`) or use the
   CONNECT-proxy method?

**desktop-mode.md sections that the D3.2 PR updates:**

- §9.1: the unit summary, its `/usr/bin` path, restart policy, no hardening
  and packaging.
- §9.2: `X-GNOME-HiddenUnderSystemd=true` and the fallback's limits.
- §9.3: the real stop sequence and its budget, the cost of an open file, and
  D3.1 recovery. The "Suspend" bullet points to 6.7, and after D3.3 carries
  the result.
- §10: a runtime-dir row, and the D0 sharing and `ExecCondition=` guard.
- §11: the D3 bullet lists D3.1 to D3.4.
