# Desktop mode D3: session-bound user unit, logout, suspend/resume (design)

Status: **proposed** (2026-12-05). Issue #178, epic #147. Parent design:
`homedrive/docs/design/desktop-mode.md` (sections 9, 10, 11). D3 is built after
D2 (#177, bounded timeouts) and D4 (#179, conflicts); this document is written
now so that the plan is ready when they land.

There is no `docs/architecture/ARCHITECTURE.md` in this repository. The
references used are `AGENTS.md`, `homedrive/PLAN.md`, the two desktop design
documents and the code on `campaign/153-nautilus`. Where this document says
**verified**, it was read in that code or in the rclone v1.76.0 / go-fuse
v2.11.0 sources in the module cache. Where it says **inferred** or **not
established**, it was not.

## 1. The ask

Ship `homedrive/linux/homedrive-desktop.service`, a systemd **user** unit that
runs `homedrive mount` while a graphical session is up and stops it at logout.
Document an XDG autostart fallback, decide the packaging, write the user docs,
and measure logout and suspend/resume on the desktop host. That last part
includes the open question of desktop-mode.md section 9.3: does systemd's
session freezer interact badly with a FUSE daemon?

## 2. Goals and non-goals

**Goals**

- G1. The mount comes up when a GNOME (or other `graphical-session.target`)
  session starts. It goes away at logout, never mounts without a session (with
  or without linger), and retries on its own after a crash.
- G2. Logout keeps the promise of D1's shutdown path: queued uploads are flushed
  (bounded), the unmount is clean or lazy, and nothing is lost. Whatever is
  still dirty uploads at the next start.
- G3. A crash or `SIGKILL` never leaves the unit in a restart loop on a dead
  mount point.
- G4. The NAS-mode units, `postinst.sh` and the development NAS-mode instance on
  the desktop host do not change.
- G5. Logout and suspend/resume are measured on the desktop host with a
  checklist the maintainer runs. The result decides whether a sleep inhibitor
  is built.

**Non-goals**

- **Adopting a D0 cache.** A cache filled by the D0 `rclone mount` unit has no
  homedrive marker, and `homedrive mount` refuses it (section 6.6). Adopting it
  would save a re-download, but it would need a new code path around a safety
  check. D3 documents "drain, then move aside" instead.
- **A Makefile target** (`install-desktop-user`). The docs give four commands;
  a target can come later if the maintainer installs from checkouts often.
- **Enabling the unit for every user at package install**
  (`systemctl --global enable`). It would start a mount for every user on the
  machine, including users with no token.
- **Unmount on suspend.** See alternative A4.
- **Shutdown/reboot while logged in** and **login with no network**. Both are
  optional checklist items (section 12, I1 and I2), not acceptance criteria.
- **Slice placement** (`Slice=session.slice` for higher priority under memory
  pressure). It may be right for a daemon that the file manager blocks on, but
  nothing measured asks for it.

## 3. Quality drivers

The drivers start from desktop-mode.md's own (fail fast, bounded resources,
NAS mode unaffected), plus:

1. **Clean logout within the stop budget.** At logout with up to 30 s of
   pending uploads and a file still open, the agent flushes, unmounts (lazily
   if it must) and exits before `TimeoutStopSec=45` runs out. systemd never
   needs `SIGKILL`.
2. **Self-recovery.** After a crash or `SIGKILL`, the next start (automatic
   restart or next login) mounts again within one `RestartSec` and needs no
   manual `fusermount3 -u`.
3. **Suspend safety.** `systemctl suspend` with a FUSE read in flight succeeds,
   and the mount works after resume. Without network after resume, uncached
   access returns `EIO` within D2's bound, and dirty files upload after the
   network returns.
4. **No NAS regression.** A NAS that installs the new `.deb` with `dpkg -i` gets
   one inert file, `/usr/lib/systemd/user/homedrive-desktop.service`, and no
   new running process, dependency or changed unit.

## 4. What exists today (verified in code)

| Fact | Where |
|---|---|
| `homedrive mount` handles SIGTERM and SIGINT through `signal.NotifyContext`. A clean stop returns nil (exit 0). | `cmd/homedrive/mount.go` |
| `Type=notify` is supported. homedrive is the only notifier: it sends `READY=1` after the mount **and** the control socket are up, and `STOPPING=1` when shutdown starts. rclone's own notify is not used because homedrive calls `MountPoint.Mount` directly. | `internal/desktop/notify.go`, `run.go` |
| Stop sequence: control server and pinner stop (pinner ≤ 2 s, then control ≤ 2 s), then `WaitForWriters` bounded by `shutdown.flush_timeout` (default **30 s**, plus a 1 s guard), then `Unmount`. On EBUSY it falls back to `fusermount3 -u -z`, then waits ≤ 5 s for the FUSE loop to end, then `VFS.Shutdown`. | `run.go`, `shutdown.go`, `control.go`, `pins/service.go` |
| rclone counts an item as "in use" when it is **open or dirty** (`item.opens != 0 \|\| item.info.Dirty`). A file that is merely held open, even read-only, therefore makes the flush wait its full timeout. | rclone `vfs/vfscache/item.go:173` |
| If the mount ends from outside (`fusermount3 -u`), the agent flushes, exits non-zero (`ErrMountEnded`), and `Restart=on-failure` remounts. | `run.go` `serve` |
| A start-up check failure exits non-zero before anything is mounted. A mount point that returns **ENOTCONN** (stale FUSE mount) is refused, with a hint to run `fusermount3 -u -z`. | `checks_mount.go` |
| The runtime dir defaults to `$XDG_RUNTIME_DIR/home-drive`, falling back to `<state dir>/run`. It is created with `MkdirAll(0700)`. `control.Prepare` **refuses** a dir with `mode & 0077 != 0` or a socket path over 107 bytes, and takes a discovery lock. | `paths.go`, `run.go`, `control/runtime.go` |
| The token file defaults to `$XDG_CONFIG_HOME/homedrive/rclone.conf`. An exclusive `flock` on `<token>.lock` is taken at start, and start is refused if the path equals NAS mode's `rclone_config`. | `paths.go`, `run.go` |
| go-fuse mounts through `fusermount3`, which exits once it has passed the fd back: **no watchdog process stays in the unit's cgroup**. The mount's filesystem type is `fuse.rclone` (`Name: "rclone"`). | go-fuse `fuse/mount_linux.go:121-167`, rclone `cmd/mount2/mount.go:30` |
| `homedrive mount` has no D-Bus code. | grep |
| The `.deb` ships `/usr/bin/homedrive` and the **system** template `homedrive@.service`. The user unit `homedrive.service` is installed only by `make install-user` (into `~/.local/bin` and `~/.config/systemd/user`). `postinst.sh` runs `sysctl --system` and `systemctl daemon-reload` (system manager only). | `.goreleaser.yml`, `Makefile`, `linux/postinst.sh` |
| D0's unit uses the **same default cache dir** (`%C/home-drive`) and token file (`%E/homedrive/rclone.conf`) as `homedrive mount`. rclone does not lock the token file. | `linux/homedrive-desktop-rclone.service` |
| `CheckCacheDir` refuses a non-empty cache dir with no `.homedrive-cache.json` marker (`ErrCacheUnmarked`). | `checks_cache.go` |

## 5. Fit

**The unit fits the existing code as written. One small code increment is
needed (G3), and one more is conditional on the live test.**

- D1's shutdown path and `Type=notify` support fit the unit of section 9.1
  unchanged. Section 6.2 checks every directive against the code.
- **Gap (needs code, child D3.1):** after `SIGKILL` or a crash, the kernel keeps
  a dead FUSE mount at the mount point. `CheckMountPoint` refuses it (ENOTCONN),
  so `Restart=on-failure` would loop for ever and the next login would fail the
  same way. The D0 unit hides this with an `ExecStartPre=`. For D3 the fix
  belongs in the start-up checks (section 6.3).
- **Conditional (child D3.4):** a logind sleep delay lock, built only if the
  checklist shows a freezer problem (section 6.7).

## 6. Proposed design

### 6.1 The unit

`homedrive/linux/homedrive-desktop.service`:

```ini
# homedrive desktop mode (`homedrive mount`), bound to the graphical session.
# Design: homedrive/docs/design/desktop-session.md  Docs: homedrive/docs/desktop-mount.md
# USER unit, shipped disabled in /usr/lib/systemd/user/ by the homedrive .deb.
# Enable it per user, from inside the graphical session:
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
# STOPPING=1 when SIGTERM starts the flush (internal/desktop/notify.go).
Type=notify
# /usr/bin from the .deb. A checkout install overrides it in a drop-in
# (homedrive/docs/desktop-mount.md).
ExecStart=/usr/bin/homedrive mount
# No ExecStop=: SIGTERM flushes uploads (shutdown.flush_timeout, default 30 s),
# unmounts, and falls back to a lazy unmount if a file is still open. The worst
# case is about flush_timeout + 10 s, so keep TimeoutStopSec above that.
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
# itself, mode 0700, and refuses a looser mode.

[Install]
WantedBy=graphical-session.target
```

Differences from the sketch in desktop-mode.md 9.1, with reasons:

| Directive | 9.1 sketch | Here | Why |
|---|---|---|---|
| `ExecStart` | `%h/.local/bin/homedrive mount` | `/usr/bin/homedrive mount` | Matches the `.deb` that ships the unit (6.5). Checkout installs add a drop-in. |
| `StartLimitIntervalSec=0` | absent | present | Same rule as every other homedrive unit (#88). Without it, five quick failures leave the unit dead until the next login. |
| `RestartSec` | 10 | 10, growing to 120 over 4 steps | 10 s keeps a short outage short. The NAS units use 60 s so that a bad token does not hammer Google's OAuth endpoint. Backoff gives both: about 30 tries per hour on a permanent failure instead of 360. `RestartSteps=` needs systemd ≥ 254; the desktop host runs 259, and older managers log "unknown key" and ignore it. |
| Comment on `Type=notify` | "mountlib can notify" | homedrive notifies | Verified: mountlib's notify is bypassed (section 4). |

### 6.2 Each directive checked against the code (question 1 of the brief)

- **`Type=notify`.** The main PID is `homedrive` itself, since `ExecStart`
  execs it directly (no `sh -c`), so the default `NotifyAccess=main` accepts
  its messages. `READY=1` arrives after the control socket listens, so
  `systemctl --user start` returns only when `homedrive ctl desktop` and the
  Nautilus extension can reach the agent. The default `TimeoutStartSec`
  (90 s) also covers a start with a slow network. D2's bounded timeouts make a
  start with no network fail in seconds (**inferred** from D2's design; D2 is
  not merged). The restart then retries.
- **Stop budget, `TimeoutStopSec=45`.** Worst case by stage: pinner 2 s, then
  control 2 s, then flush 31 s, then unmount, lazy unmount and FUSE-loop wait
  together about 1 + 1 + 5 s, then `VFS.Shutdown` (not bounded, expected
  fast). That totals about **40 s**, a 5 s margin. One case always takes the
  worst path: **a file held open at logout**. It counts as in use, so the flush
  waits the full 30 s, the unmount returns EBUSY, the lazy unmount succeeds,
  and the FUSE loop does not end within its 5 s wait because the kernel keeps
  the connection open for the holder. That case should take 37–42 s, and the
  checklist measures it (test C). The docs say: if you raise
  `shutdown.flush_timeout`, raise `TimeoutStopSec` to at least
  flush_timeout + 15 s with a drop-in.
- **Runtime dir and socket.** The default socket path is
  `/run/user/<uid>/home-drive/control.sock`: 38 bytes for a 4-digit UID, 44 at
  most, against a limit of 107. **No `RuntimeDirectory=`**, for three reasons:
  1. systemd creates that directory with mode 0755 by default, which
     `control.Prepare` rejects (`ErrRuntimeDirMode`), unless
     `RuntimeDirectoryMode=0700` is also set.
  2. systemd removes the directory at stop, including `desktop.json`, which the
     extension reads to show "agent not running" (nautilus-extension.md 6.2).
  3. The code already creates and checks the directory.
- **Environment.** The user manager gives services `HOME`, `USER`,
  `XDG_RUNTIME_DIR`, a system `PATH` (which contains `/usr/bin/fusermount3`;
  go-fuse also falls back to `/bin`) and `DBUS_SESSION_BUS_ADDRESS`. homedrive
  needs `HOME` and `XDG_RUNTIME_DIR` only. It needs no D-Bus. If D3.4 is ever
  built, it uses the **system** bus (logind), not the session bus.
  `XDG_CONFIG_HOME`, `XDG_CACHE_HOME` and `XDG_STATE_HOME` reach the unit only
  if they are set in `~/.config/environment.d/` or imported by the session; a
  value exported in `~/.bashrc` does not. The docs say so: set them in
  `environment.d`, or name the paths in `desktop.yaml`. Otherwise
  `homedrive mount` run from a shell and the same command run by the unit
  resolve different cache or state dirs. The runtime dir is unaffected,
  because `XDG_RUNTIME_DIR` is the same in both.
- **Hardening.** None, on purpose:
  - `NoNewPrivileges=true`, which the NAS user unit sets, would stop the kernel
    from honouring `fusermount3`'s setuid bit. Mount, unmount and the lazy
    unmount would all fail. This is the documented semantics of
    `no_new_privs`, and D0's unit comment says the same; it was not measured
    here.
  - systemd.exec(5) states that in user mode, `SystemCallFilter=`,
    `SystemCallArchitectures=`, `RestrictNamespaces=`,
    `MemoryDenyWriteExecute=`, `LockPersonality=`, `RestrictRealtime=` and
    `RestrictAddressFamilies=` imply `NoNewPrivileges=yes`. They are excluded
    for the same reason.
  - `ProtectSystem=`, `ProtectHome=`, `PrivateTmp=`, `PrivateDevices=`,
    `PrivateMounts=` and `PrivateUsers=` have no effect in a systemd 259 user
    manager (#124). If one did take effect, the FUSE mount would land in a
    private mount namespace that Nautilus cannot see, and `/dev/fuse` could
    disappear.
  - The homedrive-systemd skill gets a "desktop user unit" section that says
    this, so nobody "fixes" it later.
- **`LimitNOFILE`.** Not needed. Go (since 1.19) raises the soft limit to the
  hard limit at start-up, and the user manager's hard limit is 524288
  (**inferred**: Ubuntu default, not read on the host).
- **`KillMode`.** The default (control-group) fits. No helper process stays in
  the cgroup (section 4). A `fusermount3 -u -z` spawned after SIGTERM does not
  receive the initial SIGTERM. The checklist records `systemd-cgls` to confirm
  this.

### 6.3 Stale-mount recovery at start-up (child D3.1)

**Contract.** In the start-up checks, after the token lock is held and before
`CheckMountPoint` fails:

1. Act only if `stat(mount_point)` returns **ENOTCONN**, which proves that no
   daemon serves that mount.
2. Read `/proc/self/mountinfo` and find the entry whose mount point (field 5,
   with octal escapes such as `\040` decoded) equals the cleaned mount point.
   Continue only if its filesystem type (the first field after ` - `) is
   **`fuse.rclone`**: the type of both a `homedrive mount` and a D0
   `rclone mount`.
3. Run `fusermount3 -u -z <mount_point>`, falling back to `fusermount`. This is
   the same binary lookup as `rcloneMount.LazyUnmount`.
4. Log at Warn: `"recovered a stale FUSE mount left by a dead process"`, with
   `op=startup` and `path`. Then run `CheckMountPoint` again.
5. In every other case (another fstype, no mountinfo entry, a failing
   `fusermount3`), return the existing `ErrMountPointMounted` error with its
   hint unchanged.

**Seams.** A new file `internal/desktop/stale_linux.go`, plus
`stale_other.go`, which always reports "not recovered". It exposes
`recoverStaleMount(path string, mountinfo io.Reader, unmount func(string) error) (bool, error)`.
`Deps` gains an optional `RecoverStale func(path string) (bool, error)`; nil
selects the real one, the same pattern as `IsMount`. `startupChecks` calls it
only when `CheckMountPoint` returns an error that wraps `syscall.ENOTCONN`.
That needs `CheckMountPoint` to keep `ENOTCONN` in its error chain, which is a
one-line change from `%q is a stale FUSE mount` to `%w`-wrapping.

**Safety.** ENOTCONN can only come from a FUSE mount whose daemon is gone. The
fstype check keeps any non-rclone FUSE mount away from the code. A lazy unmount
of a dead mount loses nothing: its cache data is already on disk, and dirty
items re-upload at the next start (D1).

**Size.** About 80 lines of code and 100 lines of table-driven tests:
mountinfo parsing with escapes, a wrong fstype, a missing entry, an unmount
failure, and the wiring with a fake `RecoverStale`.

### 6.4 XDG autostart fallback (documented only, not shipped)

The docs page gives this file for desktops that do not start
`graphical-session.target`:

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

`X-GNOME-HiddenUnderSystemd=true` makes `systemd-xdg-autostart-generator` and
a systemd-managed gnome-session **skip** the entry. On a desktop that has
`graphical-session.target`, the file is then inert, and installing both the
file and the unit cannot start two agents. Desktops without systemd session
management ignore the key and run the entry. This is taken from
systemd-xdg-autostart-generator(8) and was **not tested here**; checklist item
I3 tests it.

Documented limits of the fallback:

- No restart.
- No stop timeout.
- No stale-mount cleanup outside D3.1.
- The stop signal at logout depends on the desktop. A `SIGHUP` would kill the
  agent without a flush, because `homedrive mount` handles only SIGTERM and
  SIGINT (**not established** what lightweight desktops send).

### 6.5 Packaging (question 4 of the brief)

**Decision (recommended, K1):** the existing `homedrive` `.deb` ships the unit,
**disabled**, and gains `Recommends: fuse3`.

`.goreleaser.yml`, nfpm entry `homedrive`:

```yaml
    recommends:
      - fuse3
    contents:
      # ... existing entries unchanged ...
      - src: homedrive/linux/homedrive-desktop.service
        dst: /usr/lib/systemd/user/homedrive-desktop.service
        file_info:
          mode: 0644
```

- **Not `type: config`.** The system unit is a conffile, but Debian policy
  keeps `/usr` files out of conffiles. Users override a user unit with
  `systemctl --user edit`, which creates a drop-in in `~/.config`.
- `/usr/lib/systemd/user` is in every user manager's search path, merged-/usr
  or not.
- **`postinst.sh` is unchanged.** It must not touch user managers: it runs as
  root, and the precedent is `nautilus-postinst.sh`. A user manager reads new
  unit files at its next `daemon-reload` or login, and the docs say
  `systemctl --user daemon-reload` after install. After an **upgrade**, a
  running agent keeps the old binary until
  `systemctl --user restart homedrive-desktop.service`. The docs say that too.
  Restarting drops the mount for a few seconds, so it is never done
  automatically.
- **Effect on a NAS.**
  - With `dpkg -i`, which is how the NAS is installed, Recommends are ignored.
    The only change is one inert file that is not enabled and has no
    `graphical-session.target` to attach to. Even if it were enabled by
    mistake, `Requisite=` makes it fail at once.
  - With `apt install ./homedrive_*.deb`, apt installs `fuse3` by default
    (about 1 MB, one setuid binary), unless `--no-install-recommends` is
    given. That is the cost of K1, and section 7 says it was accepted.
  - The NAS unit files and their install paths do not change.

### 6.6 Coexistence (question 5 of the brief) and switching from D0

| | Dev NAS-mode instance | D0 `rclone mount` unit | D3 desktop unit |
|---|---|---|---|
| Unit | `homedrive.service` (user, `default.target`) | `homedrive-desktop-rclone.service` | `homedrive-desktop.service` |
| Token | its own explicit `rclone_config` (enforced: `CheckTokenNotNAS`) | `%E/homedrive/rclone.conf`, **no lock** | `%E/homedrive/rclone.conf` + `flock` |
| Cache | none | `%C/home-drive`, **no marker** | `%C/home-drive` + marker |
| Runtime dir / ports | HTTP 6090 (or its configured port) | rclone, none | `/run/user/<uid>/home-drive/`, no TCP |
| Mount point | `local_root` (`~/gdrive`), not a mount | `~/HomeDrive` | `~/HomeDrive` |

- **The unit itself needs nothing** for the dev NAS-mode instance: no shared
  name, port, runtime dir or token. The binary's start-up checks already
  enforce the rest (overlap with `local_root`, NAS token path).
- **D0 and D3 must not both be enabled.** They share the mount point, the token
  file (D0 takes no lock, so it is a two-writer race) and the cache dir. If
  both start, whichever starts second fails its checks and retries with
  backoff. No `Conflicts=`: see alternative A5.

**Switching from D0** (docs page section). Written for the user to run:

1. With D0 still running, wait until no upload is pending.
   `grep -rlE '"Dirty": true' "${XDG_CACHE_HOME:-$HOME/.cache}/home-drive/vfsMeta"`
   must print nothing. Verified: rclone writes `Dirty` with
   `json.Encoder.SetIndent("", "\t")`, which gives `"Dirty": true`.
2. Stop and disable D0:
   `systemctl --user disable --now homedrive-desktop-rclone.service`.
3. Move the D0 cache aside. It has no marker, so `homedrive mount` refuses it
   (`ErrCacheUnmarked`):
   `mv ~/.cache/home-drive ~/.cache/home-drive.d0`. Delete that copy later, by
   name. Alternatively, set `cache.dir` in `desktop.yaml`.
4. Keep the token file. `~/.config/homedrive/rclone.conf` is already the
   default `token_file`.
5. `systemctl --user daemon-reload && systemctl --user enable --now homedrive-desktop.service`,
   from a terminal inside the graphical session (`Requisite=` refuses a start
   from SSH).

### 6.7 Suspend and resume (question 2 of the brief): options, cost, evidence

**What is known.** On suspend, the kernel freezes user space. If a client is
blocked in a FUSE request whose daemon is already frozen, the client cannot
freeze, and suspend aborts after the kernel's 20 s freezer timeout. systemd
(≥ 256) can also freeze `user.slice`, which holds both the agent and its
clients, before it writes to `/sys/power/state`. Several things are **not
established**:

- whether systemd 259 on Ubuntu 26.04 freezes user sessions by default (the
  `SYSTEMD_SLEEP_FREEZE_USER_SESSIONS` setting of `systemd-suspend.service`);
- whether kernel 7.0's FUSE request wait is freezable;
- how a cgroup-v2 freeze treats a task sleeping in a FUSE wait.

**Options.**

| | Option | Code | Behaviour cost | Does it address the risk? |
|---|---|---|---|---|
| **S0** | Do nothing | 0 | none | Only if the risk does not show on the host. |
| S1 | Wrap `ExecStart` in `systemd-inhibit --what=sleep --mode=delay` | 0 Go, unit change | The lock is never released early, so **every** suspend waits the full `InhibitDelayMaxSec` (5 s default). The main PID becomes `systemd-inhibit`, so `NotifyAccess=all` is needed. Nothing is flushed. | No: it delays sleep without quiescing anything. **Rejected.** |
| **S2** | In-process logind delay lock (child D3.4): take `Inhibit("sleep", "homedrive", ..., "delay")` on the **system** bus. On `PrepareForSleep(true)`: stop starting new remote operations (through D2's `GuardFs`, which then returns `EIO` at once), cancel in-flight remote reads, flush bounded to `InhibitDelayMaxUSec` − 1 s, then close the lock fd. On `PrepareForSleep(false)`: resume and take a new lock. | About 250–350 lines with tests (`internal/desktop/sleep_linux.go`, wiring in `run.go`, a fake-bus test). New direct dependency `github.com/godbus/dbus/v5`, pure Go, not in `go.sum` today; the arm64 size delta is not measured. NAS mode links it but never calls it. | Up to about 4 s added to a suspend while uploads are pending; 0 when idle. If homedrive fails to release, logind proceeds after `InhibitDelayMaxSec` anyway. | Partly. It shortens the window in which a FUSE request can be outstanding at freeze time, but a request that arrives between release and freeze is still possible. Whether that is enough is itself measured (rerun of test G). Depends on D2 exposing a "quiesce" switch on `GuardFs` (**not established**: D2 is not designed with one). |
| S3 | Unmount at suspend, remount at resume | about 150 lines plus a system-sleep hook (a user unit cannot order against `sleep.target`) | Every open file breaks (`ENOTCONN`) at every suspend. | Yes, completely. **Rejected** (A4). |

**Recommendation: do not build anything before the evidence. Run the
checklist; S0 stays unless test G fails.**

Evidence rule (section 12, tests E to H):

- **S0, close the question**, when all three runs of test G (a FUSE read in
  flight at suspend) suspend and resume normally, the kernel log has no
  `Freezing ... failed` / `refusing to freeze` line, systemd logs no failure to
  freeze, and the mount answers after resume. "Do not build it" is the
  expected outcome if the host behaves.
- **Build D3.4 (S2)** when any run of E, F or G aborts or hangs the suspend,
  delays it by ≥ 20 s, or leaves the mount dead after resume. Then rerun G
  three times with D3.4. If it still fails, document it as a known limit and
  bring S3 back to the maintainer.
- If the host turns out not to freeze user sessions at all, record that. The
  result then covers only the kernel freezer, and a distro that enables
  session freezing is untested.

## 7. Alternatives considered

- **A1. Packaging K2: a separate `homedrive-desktop` meta package**, which
  `Depends: homedrive, fuse3` and carries the unit. Strongest form: it follows
  the precedent of `homedrive-nautilus`. A NAS gets **nothing** new, not even
  an inert file, and `apt install` on a NAS can never pull `fuse3`. The desktop
  gets a hard dependency instead of a Recommends. *Loses* on cost only: one
  more nfpm entry, one more release artifact and one more package to install,
  for a single 40-line file. Meanwhile the NAS is installed with `dpkg -i`,
  which ignores Recommends, and desktop-mode.md section 7 (accepted by the
  maintainer) already planned "the `.deb` gains `Recommends: fuse3`". It is the
  right choice if the maintainer wants the NAS package byte-identical in
  behaviour. Open question 1.
- **A2. Packaging K3: ship nothing; the docs say to copy the unit from the
  repo** (as for D0). Strongest form: zero packaging risk. *Loses:* a `.deb`
  user then has no unit matching `/usr/bin/homedrive`, and upgrades never
  refresh the unit.
- **A3. Stale-mount cleanup in the unit (`ExecStartPre=`/`ExecStopPost=`, as in
  D0)** instead of D3.1. Strongest form: no Go, and it is already proven by
  D0. *Loses:* the unit cannot read `desktop.yaml`, so it only covers the
  default `%h/HomeDrive`. A custom `mount_point` silently loses recovery, and
  the autostart fallback gets none at all. D3.1 covers every path and every
  launcher.
- **A4. Unmount at suspend (S3).** Strongest form: it takes FUSE out of the
  freezer question entirely. *Loses:* it breaks every open file at every
  suspend, which is worse than a rare aborted suspend, and it needs a system
  hook, which the user-level packaging avoids.
- **A5. `Conflicts=homedrive-desktop-rclone.service`.** Strongest form:
  starting one unit stops the other, which turns a misconfiguration into a
  clean switch. *Not chosen* because both units are pulled in by
  `graphical-session.target` at login. How systemd resolves two conflicting
  `Wants=` jobs in the session's start transaction (drop one job, or fail the
  transaction) is **not established**, and a failed transaction there would
  break the login. The binary already refuses to stack a mount. Open question
  5.
- **A6. `RuntimeDirectory=home-drive` with `RuntimeDirectoryMode=0700` and
  `RuntimeDirectoryPreserve=yes`.** Strongest form: systemd owns the
  directory's lifecycle. *Loses:* it duplicates code that already exists and
  checks the mode. Any mistake in the three directives (0755 by default,
  removed at stop) breaks start-up or the extension's "agent not running"
  view.

## 8. Consequences

**Better.**

- The desktop agent starts and stops with the session.
- A crash recovers by itself.
- Logout flushes uploads, which D0 never did.
- `.deb` users get the unit and the FUSE helper with one install.

**Worse.**

- A file held open at logout always costs the full 30 s flush. rclone counts
  open as in use, and the log then says "uploads still pending" even when
  nothing is dirty. That makes the log misleading but loses nothing. A later
  issue could make the flush wait only for dirty items.
- `apt install` on a NAS pulls `fuse3` unless `--no-install-recommends` is
  given.
- The unit carries no hardening. That is the price of setuid `fusermount3`.

**Harder to change later.**

- The unit name `homedrive-desktop.service` and its install path become part of
  the package interface. Users' drop-ins and `enable` symlinks depend on them.
- `Recommends: fuse3` is easy to add and awkward to remove: apt keeps it
  installed.

## 9. Cross-cutting concerns

- **Security.**
  - No hardening (6.2).
  - The token, cache and state permissions are D1's, unchanged: 0600/0700 and
    lock files.
  - The `.deb` adds no setuid file itself. `fuse3` brings `fusermount3`.
  - D3.1 runs `fusermount3 -u -z` only on a `fuse.rclone` mount that answers
    ENOTCONN.
- **Privacy.** Not affected. Nothing new is stored or sent, and the logs carry
  paths only, as before.
- **Observability.**
  - `journalctl --user -u homedrive-desktop`.
  - The existing log lines show the outcome of a stop: `"unmounted"` with
    `lazy` and `flush_timed_out`, `"mount is busy, falling back to lazy
    unmount"`, and `"uploads still pending at flush timeout ..."`.
  - D3.1 adds one Warn line.
  - `systemctl --user status` shows `STOPPING` during the flush.
  - MQTT is D5's and is not touched.
- **Failure modes.**
  - Bad token, mount point not empty, or cache on the wrong disk: exit 1,
    retried with backoff up to every 120 s, with the reason in the journal.
  - Stale mount: recovered (D3.1).
  - Stop timeout: `SIGKILL`, then D3.1 recovers at the next start.
  - No network at start: D2 fails fast and the restart retries.
- **Rollout and migration.**
  - The unit is not enabled by the package; each user opts in.
  - D0 users follow 6.6.
  - Rollback is `systemctl --user disable --now homedrive-desktop.service`.
    The cache and its dirty items stay and upload at the next start.

## 10. Impact on existing conventions

- **homedrive-systemd skill and the NAS user unit set `NoNewPrivileges=true`.**
  The desktop unit deliberately drops it, and the skill gets a section saying
  so.
- **`RestartSec=60` everywhere else.** The desktop unit uses 10 s with backoff
  to 120 s. On the NAS, the skill's "No `RestartSteps=`: the NAS runs systemd
  252" stays true: this directive is desktop-only.
- **User units installed by the `.deb`.** This is new: until now only
  `make install-user` installed one, into `~/.config/systemd/user`.
- **desktop-mode.md 9.1 sketch.** `ExecStart` path, restart policy and the
  `Type=notify` comment change (section 14).
- **Stale text elsewhere, noticed while reading** (not edited here):
  - desktop-mode.md section 5 still reports the `mount2` "fd 3 is not a
    socket" failure as a go-fuse/fuse3 issue. dev-environment.md and #184
    later traced it to AppArmor confinement of the snap `go`.
  - nautilus-extension.md section 3 says D1 starts no HTTP server, which the
    control server has since changed.

## 11. Confirmation

- **D3.1:** table-driven tests (6.3), run with `make test` and with
  `orb run -m dev -- go test -race ./homedrive/...`. Checklist test D is the
  live proof.
- **D3.2, CI** (`.github/workflows/homedrive-package.yml`, the existing
  `Inspect` step, extended):
  - `dpkg-deb -c dist/homedrive_*.deb` lists
    `./usr/lib/systemd/user/homedrive-desktop.service`.
  - `dpkg-deb -f ... Recommends` contains `fuse3`, and `Depends` does not.
  - Run on `homedrive/linux/homedrive-desktop.service`: `grep -q
    '^WantedBy=graphical-session.target$'` must succeed, and `! grep -qE
    '^(WantedBy=default.target|NoNewPrivileges|Protect|Private|SystemCallFilter|RestrictNamespaces|MemoryDenyWriteExecute)'`
    must hold.
  - Optional, kept only if the runner allows it:
    `systemd-analyze --user verify` after `dpkg -i` of the built package.
- **D3.2, review questions:**
  - Is `homedrive/linux/homedrive@.service`, `homedrive.service` or
    `postinst.sh` in the diff? The answer must be no.
  - Does the docs page tell checkout users to use a drop-in rather than edit
    the unit?
- **D3.3:** the filled-in results table (section 12, "Record") is attached to
  #178, and the decision S0 or D3.4 is stated with the evidence line that
  decided it.

## 12. Live checklist (maintainer only, at the desktop)

**Who and when.** The maintainer, physically at the desktop, inside a GNOME
session, after D3.1 and D3.2 are merged on the campaign branch (and D2 and D4,
which come first). No agent runs this, because it enables a unit and logs out
the session. Budget about 2 hours, with three logouts and five suspends.
**Save your work first:** a failed suspend can, in the worst case, need a hard
power-off.

**Isolation.**

- Everything belongs to a test instance named `hd-d3`, with its own binary,
  `desktop.yaml`, token copy, mount point, state, cache and runtime dir, and
  the scratch Drive folder `gdrive:homedrive-d3-test`.
- The test unit is `hd-d3-test.service`, a copy of the shipped unit in which
  only `Description=` and `ExecStart=` differ. It lives in
  `~/.config/systemd/user/` and is removed at the end.
- It never touches `homedrive.service` (the dev instance), its `local_root`,
  state or token, a real `homedrive-desktop*.service`, or `~/HomeDrive`.
- Pitfall: the NAS agent may sync the Drive root (desktop-mode.md 3.4, #146).
  If it does, it pulls the scratch folder (about 1 GiB of fixtures) and may
  create `.old.<N>` copies. The `rclone purge` at the end deletes them on
  Drive, and the NAS agent propagates the deletion. If that is not acceptable,
  pick a scratch folder the NAS does not sync (open question 4).

### Setup

```bash
# S1. Variables, reloaded after every login with: . ~/hd-d3-test/env.sh
mkdir -p ~/hd-d3-test && cat > ~/hd-d3-test/env.sh <<'EOF'
export T="$HOME/hd-d3-test"
export RT="$XDG_RUNTIME_DIR/hd-d3"
export MP="$T/mnt"
export R=gdrive:homedrive-d3-test
ctl() { "$T/homedrive" ctl desktop --runtime-dir "$RT" "$@"; }
rc()  { rclone --config "$T/cli.conf" "$@"; }
j()   { journalctl --user -u hd-d3-test.service -o short-precise --no-pager --since "$1"; }
EOF
. ~/hd-d3-test/env.sh

# S2. Baseline that must be identical at the end
{ date -Is; uname -r; systemd --version | head -1
  loginctl show-user "$USER" -p Linger
  systemctl --user is-active graphical-session.target
  systemctl --user list-units 'homedrive*' --all --no-pager
  systemctl --user show homedrive.service -p ActiveEnterTimestamp -p NRestarts -p MainPID
  findmnt -rn -t fuse.rclone
  cat /sys/power/mem_sleep
  systemctl show systemd-suspend.service -p Environment
  systemctl cat systemd-suspend.service | grep -i freeze
} > "$T/before.txt" 2>&1; cat "$T/before.txt"

# S3. Directories (runtime dir 0700; socket path well under 108 bytes)
mkdir -p "$T"/{src,state,cache} && install -d -m 0700 "$RT"
echo -n "$RT/control.sock" | wc -c           # expect < 108

# S4. Own token copies: one for the agent, one for the rclone CLI (never two processes on one file)
cp ~/.config/homedrive/rclone.conf "$T/rclone.conf"   # or any file with a working "gdrive" remote that is NOT the dev instance's
cp "$T/rclone.conf" "$T/cli.conf"; chmod 600 "$T/rclone.conf" "$T/cli.conf"
rc listremotes                                         # expect: gdrive:

# S5. Fixtures (remote r1-r3: 200 MiB each, never read through the mount until test G)
for i in 1 2 3; do head -c 200M /dev/urandom > "$T/src/r$i.bin"; done
head -c 300M /dev/urandom > "$T/src/big-logout.bin"
echo small > "$T/src/small.txt"; echo u1 > "$T/src/u1.txt"; mkdir -p "$T/src/sub"; echo u2 > "$T/src/sub/u2.txt"
(cd "$T/src" && md5sum r*.bin big-logout.bin small.txt) > "$T/src.md5"
rc copy "$T/src" "$R" --exclude big-logout.bin
rc lsf -R "$R"                                         # expect r1-3.bin, small.txt, u1.txt, sub/, sub/u2.txt

# S6. Test config
cat > "$T/desktop.yaml" <<EOF
remote: "$R"
mount_point: $MP
token_file: $T/rclone.conf
state_dir: $T/state
runtime_dir: $RT
cache:
  dir: $T/cache
  max_size: 2GiB
EOF

# S7. Binary from the branch under test (run from the checkout)
go build -o "$T/homedrive" ./homedrive/cmd/homedrive && "$T/homedrive" --version

# S8. Test unit = shipped unit with only Description and ExecStart changed
mkdir -p ~/.config/systemd/user
sed -e 's|^Description=.*|Description=homedrive D3 live test (temporary)|' \
    -e "s|^ExecStart=.*|ExecStart=$T/homedrive mount --config $T/desktop.yaml|" \
    homedrive/linux/homedrive-desktop.service > ~/.config/systemd/user/hd-d3-test.service
diff homedrive/linux/homedrive-desktop.service ~/.config/systemd/user/hd-d3-test.service  # expect exactly 2 changed lines

# S9. Enable (to test the start at login) and start
systemctl --user daemon-reload
systemctl --user enable --now hd-d3-test.service
systemctl --user status hd-d3-test.service --no-pager     # expect active (running)
findmnt -rn -M "$MP"                                      # expect FSTYPE fuse.rclone
ctl mount                                                 # expect state mounted
ls "$MP"                                                  # expect r1.bin r2.bin r3.bin small.txt sub u1.txt
systemd-cgls --user-unit hd-d3-test.service --no-pager    # record: only the homedrive process
cat "$MP/small.txt"                                       # caches small.txt (used in test H)
```

### Tests

For each test, write the start time first (`date -Is > "$T/<X>.t0"`) and read
the journal afterwards with `j "$(cat "$T/<X>.t0")"`. A stop lasts from the
`Stopping hd-d3-test.service` line to `Deactivated successfully` (or
`Stopped`).

**A. Logout, idle mount.**

1. `date -Is > "$T/A.t0"`, then log out from the GNOME menu.
2. At the login screen, switch to a text console (Ctrl+Alt+F3) and log in
   there. Run `. ~/hd-d3-test/env.sh`, then:
   - `systemctl --user is-active hd-d3-test.service graphical-session.target`:
     expect `inactive` twice.
   - `findmnt -rn -M "$MP"; echo rc=$?`: expect `rc=1`.
   - `systemctl --user start hd-d3-test.service; echo rc=$?`: expect a failure
     naming `graphical-session.target` (Requisite). Never mounts without a
     session.
   - `exit`, then return to the graphical login (Ctrl+Alt+F1 or F2).
3. Log in to GNOME, `. ~/hd-d3-test/env.sh`, then `j "$(cat "$T/A.t0")"`.
   Expect:
   - the stop takes < 5 s;
   - `"unmounted"` with `"lazy":false,"flush_timed_out":false`;
   - no `Killing` line;
   - a new `Started` after login;
   - `ls "$MP"` works.

**B. Logout with dirty uploads.**

1. Copy, wait and record the upload state:

   ```bash
   cp "$T/src/big-logout.bin" "$MP/"
   cp "$T/src/small.txt" "$MP/small-logout.txt"
   sleep 8
   ctl mount --format json   # record uploads.queued and uploads.in_progress
   date -Is > "$T/B.t0"
   ```

2. Log out at once.
3. Log in, `. ~/hd-d3-test/env.sh`, then `j "$(cat "$T/B.t0")"`. Expect:
   - the stop takes 31–40 s;
   - `"uploads still pending at flush timeout"` if the 300 MiB upload needs
     more than about 30 s on this link (if it finished, record that and repeat
     with a 1 GiB file);
   - `"lazy":false`;
   - no `Killing` line.
4. Right after login, `grep -rlE '"Dirty": true' "$T/cache/vfsMeta"` lists
   `big-logout.bin` (unless it has already re-uploaded).
5. Measure the re-upload:

   ```bash
   until rc size --json "$R/big-logout.bin" 2>/dev/null | grep -q '"bytes":314572800'; do sleep 5; done; date -Is
   ```

   Record the delay since login.
6. Check the content: `rc md5sum "$R" --include big-logout.bin` matches
   `grep big-logout "$T/src.md5"`. Then `rc lsf "$R" | grep -c '^big-logout.bin$'`
   must print `1` (no duplicate from the cancelled upload).
   `rc lsf "$R" | grep small-logout.txt` is present.

**C. Logout with open files.**

1. Start a holder that survives logout (lingering manager), and a
   session-bound one:

   ```bash
   systemd-run --user --unit=hd-d3-holder --collect -- sh -c 'exec 3<"$0"; exec sleep infinity' "$MP/small.txt"
   gnome-text-editor "$MP/u1.txt" &   # do not modify it
   date -Is > "$T/C.t0"
   ```

2. Log out.
3. Optional: from a text console (as in A2), find the holder's PID with
   `systemctl --user show -p MainPID --value hd-d3-holder` and run
   `cat /proc/<that PID>/fd/3`. Record the error, expected `Transport endpoint
   is not connected` or `No such device`.
4. Log in, then `j "$(cat "$T/C.t0")"`. Expect:
   - `"mount is busy, falling back to lazy unmount"`;
   - `"lazy":true`;
   - the stop takes **37–42 s**;
   - no `Killing` line (if there is one, record it: the margin is too thin);
   - the new mount is up after login.
5. `systemctl --user stop hd-d3-holder`.

**D. Crash recovery (D3.1).**

1. `date -Is > "$T/D.t0"; systemctl --user kill --signal=SIGKILL hd-d3-test.service`.
2. Immediately: `stat "$MP"` fails with `Transport endpoint is not connected`.
3. Wait 15 s, then `j "$(cat "$T/D.t0")"`. Expect:
   - the unit failed, then a restart after about 10 s;
   - `"recovered a stale FUSE mount left by a dead process"`;
   - `"mounted"`;
   - `ls "$MP"` works.

   Record the time from the kill to `mounted`.

**E. Suspend/resume with network, idle.**

1. `date -Is > "$T/E.t0"; systemctl suspend`. Wait at least 60 s, then wake
   the machine.
2. Read the logs:

   ```bash
   journalctl -b --since "$(cat "$T/E.t0")" -u systemd-suspend.service --no-pager
   journalctl -k -b --since "$(cat "$T/E.t0")" --no-pager | grep -iE 'freez|PM: suspend|refusing'
   j "$(cat "$T/E.t0")"
   ```

   Expect a sleep entry and a return, no freeze failure, and no error from
   hd-d3-test.
3. Check the mount: `ls "$MP"`, `cat "$MP/small.txt"`, `ctl mount`.
4. `rc copyto "$T/src/small.txt" "$R/after-resume.txt"`, then time until
   `ls "$MP"` shows it. Expect up to about 30 s (the poll interval).

**F. Suspend with an upload in progress.**

1. `cp "$T/src/r1.bin" "$MP/up-suspend.bin"; sleep 8; date -Is > "$T/F.t0"; systemctl suspend`.
   Wake after 60 s.
2. Read the logs as in E2.
3. Measure the time until
   `rc size --json "$R/up-suspend.bin" | grep -q '"bytes":209715200'`
   succeeds.
4. `rc md5sum "$R" --include up-suspend.bin` equals the `r1.bin` line of
   `src.md5`, and `rc lsf "$R" | grep -c '^up-suspend.bin$'` prints `1`.

**G. Freezer probe: a FUSE read in flight at suspend.** Three runs, with
N = 1, 2 and 3. Each run uses a file that has never been read.

1. `date -Is > "$T/G$N.t0"; cat "$MP/r$N.bin" > /dev/null & sleep 2; systemctl suspend`.
2. Wake after 60 s. Run `wait %1; echo cat-rc=$?`, then read the logs as in E2
   using `G$N.t0`.
3. Record, for each run:
   - did the machine actually sleep, or did it come back at once?
   - any `Freezing ... failed`, `refusing to freeze`, `Failed to freeze` or
     `user.slice` line;
   - the `cat` exit code;
   - is the mount alive (`ls "$MP"`)?
4. Optional: repeat once while Files (Nautilus) has `$MP` open and is copying
   `r3.bin` to `/tmp`.

**H. Resume without network.**

1. Take the whole host offline: `date -Is > "$T/H.t0"; nmcli networking off`.
   This affects the whole host. The dev instance only logs Drive errors and
   retries, and nothing of its own is touched. If you do not want that, see
   open question 3.
2. `systemctl suspend`; wake after 60 s.
3. Measure:
   - `time cat "$MP/small.txt"`: cached, expect instant.
   - `time cat "$MP/u1.txt"`: never read, expect `EIO` within D2's bound
     (seconds, not minutes).
   - `time ls "$MP/sub"`: never listed, same expectation.
   - `echo offline > "$MP/offline.txt"`: expect success at once (queued).
4. `nmcli networking on; date -Is`. Time until `rc lsf "$R" | grep -q offline.txt`
   succeeds (the trial saw up to 5 min of backoff), then run
   `time cat "$MP/u1.txt"`, which should now succeed.

**Optional items.**

- **I1.** Log in with networking off, then turn it on. Record the time until
  the mount appears; the restart backoff bounds it at 120 s.
- **I2.** Reboot while logged in, with a dirty file. Check the journal of the
  previous boot (`journalctl --user -b -1 -u hd-d3-test.service`) to see
  whether the flush had network.
- **I3.** Install the autostart file of 6.4 as
  `~/.config/autostart/hd-d3-test.desktop`, with `Exec=$T/homedrive mount
  --config $T/desktop.yaml` written out in full. Run
  `systemctl --user daemon-reload`, then
  `systemctl --user list-units --all --no-pager | grep -i 'hd.*autostart'`.
  Expect nothing: the entry is skipped. **Delete the file before the next
  login.**

### Record (attach to #178)

| Test | Stop duration | `lazy` / `flush_timed_out` | `Killing`? | Upload / re-upload delay | md5 ok, duplicates | Suspend ok? Freeze lines | Mount after | Notes |
|---|---|---|---|---|---|---|---|---|
| A … H, G1-3 | | | | | | | | |

Also record: the contents of `before.txt`, whether systemd froze `user.slice`
(the logs from E), `mem_sleep`, and the decision S0 or D3.4 with the line that
decided it (section 6.7).

### Clean up (and verify nothing is left)

```bash
. ~/hd-d3-test/env.sh
cp "$T/before.txt" ~/hd-d3-before.txt                  # keep the baseline with your results
systemctl --user disable --now hd-d3-test.service
systemctl --user stop hd-d3-holder.service 2>/dev/null
rm -f ~/.config/systemd/user/hd-d3-test.service ~/.config/autostart/hd-d3-test.desktop
systemctl --user daemon-reload; systemctl --user reset-failed hd-d3-test.service hd-d3-holder.service 2>/dev/null
findmnt -rn -M "$MP" && fusermount3 -u -z "$MP"
nmcli networking on
rc purge --drive-use-trash=false "$R"
rm -rf "$RT" "$T"                                      # includes both token copies
# verify
systemctl --user list-unit-files 'hd-d3*' --no-pager   # expect: 0 unit files listed
ls ~/.config/systemd/user/graphical-session.target.wants/ | grep hd-d3   # expect nothing
findmnt -rn -t fuse.rclone                             # expect the same lines as in ~/hd-d3-before.txt
systemctl --user show homedrive.service -p ActiveEnterTimestamp -p NRestarts -p MainPID   # same as before
```

## 13. Child issues (one PR each, in order)

| # | Title | Depends on | Size | Files | Verified by |
|---|---|---|---|---|---|
| D3.1 | Recover a stale `fuse.rclone` mount at start-up | D1 (merged). Independent of D2 and D4 | S, about 180 lines with tests | `internal/desktop/stale_linux.go`, `stale_other.go`, `checks_mount.go` (wrap ENOTCONN), `run.go` (call), `Deps` in `run.go`, tests | Unit tests (6.3); both CI pipelines of AGENTS.md; checklist test D |
| D3.2 | `homedrive-desktop.service`, packaging, docs | none (D3.1 for the full recovery story) | S–M, about 250 lines, mostly docs | `homedrive/linux/homedrive-desktop.service` (new), `.goreleaser.yml`, `.github/workflows/homedrive-package.yml`, `homedrive/docs/desktop-mount.md` (new: install, token, `desktop.yaml` minimum, start/stop, checkout drop-in, environment.d note, switching from D0, autostart fallback, stop budget), `homedrive/docs/desktop-rclone-mount.md` (pointer to the switch section), `.claude/skills/homedrive-systemd/SKILL.md` (desktop unit section), `homedrive/README.md` (one link) | CI checks of section 11; a reviewer confirms that no NAS unit or `postinst.sh` changed; the PR body states the packaging decision (6.5) |
| D3.3 | Live measurement on the desktop host (maintainer) | D2, D4, D3.1, D3.2 merged | Maintainer session, about 2 h; then a doc PR of about 60 lines that an agent can write from the recorded table | Results into `homedrive/docs/desktop-mount.md` ("Measured") and desktop-mode.md 9.3 | Results table attached to #178; the S0/D3.4 decision is stated |
| D3.4 | *Conditional:* logind sleep delay lock (S2) | D3.3 showing a failure; D2's `GuardFs` (a quiesce switch, to be added) | M, about 300 lines + `godbus/dbus/v5` | `internal/desktop/sleep_linux.go`, `sleep_other.go`, `run.go`, `go.mod`/`go.sum`, docs | Fake-bus tests; arm64 size delta in the PR; checklist test G rerun three times |

Children D3.1 and D3.2 can be worked in parallel. #178 closes after D3.3 when
the outcome is S0, or after D3.4 otherwise.

## 14. Decisions the maintainer may want to rediscuss

| Decision | Alternatives | Why this one | How to reverse |
|---|---|---|---|
| No hardening directives in the desktop unit | `NoNewPrivileges=true` as in the NAS user unit | setuid `fusermount3` must work; the Protect* set has no effect in user mode anyway (#124) | Not reversible while FUSE goes through `fusermount3`. Revisit only if go-fuse direct mount (privileged) is ever used |
| `ExecStart=/usr/bin/homedrive`, drop-in for checkouts | `%h/.local/bin` (9.1); two unit files; `sh -c` via PATH | Matches the package that ships it; PATH lookup could hit a stale `/usr/local/bin` binary (see `postinst.sh`) | Edit one line; drop-ins keep working |
| Ship in the `homedrive` `.deb`, disabled, `Recommends: fuse3` (K1) | K2 separate meta package; K3 docs only | Smallest change; matches desktop-mode.md 7; NAS installs with `dpkg -i` | Move the entry into a new nfpm package; nothing else changes |
| No `RuntimeDirectory=` | `RuntimeDirectory=` + `Mode=0700` + `Preserve=yes` | Code already creates and checks it; keeps `desktop.json` after stop | Add the three directives together |
| Stale-mount recovery in Go (D3.1) | `ExecStartPre=` as in D0 | Covers any `mount_point` and the autostart fallback | Drop D3.1, add D0's two lines (default path only) |
| `RestartSec=10`, backoff to 120 s, `StartLimitIntervalSec=0` | 10 s flat (9.1); 60 s flat (NAS, D0) | Fast after a blip, gentle on OAuth when the failure is permanent | Change three values |
| No `Conflicts=` with the D0 unit | `Conflicts=homedrive-desktop-rclone.service` | Effect on the login transaction not established | Add one line after testing a login with both enabled |
| No sleep inhibitor unless test G fails | Build S2 pre-emptively | The issue says "if they do"; S2 adds a dependency and ~300 lines for a risk not yet seen | Implement D3.4 |
| No `AssertPathExists=` for the token | D0's assert on the default path | `token_file` is configurable; an assert on the default path would fail a valid custom setup; the binary logs the real path | Add the assert if every user keeps the default path |
| D0 cache moved aside, not adopted | A `--adopt-cache` flag that writes the marker | Keeps D1's cache-dir safety check simple | New issue for the flag |

## 15. Open questions

1. **Packaging K1 or K2** (6.5, A1): one `.deb` with `Recommends: fuse3`, or a
   separate `homedrive-desktop` package so that a NAS gets nothing new?
   Recommended: K1.
2. **Restart values**: are 10 s rising to 120 s right for the desktop, or should
   the desktop match the NAS's flat 60 s?
3. **Test H takes the whole host offline** (`nmcli networking off`) for a few
   minutes, which the dev NAS-mode instance will notice (Drive errors, no data
   touched). Acceptable? The alternative is the trial's per-process method: a
   throwaway local CONNECT proxy plus `Environment=HTTPS_PROXY=` in the test
   unit, then killing the proxy. It is precise but needs a small proxy script.
4. **Scratch Drive folder**: does the NAS agent still sync the Drive root (#146)?
   If so, which folder is outside every NAS-synced remote, or is it acceptable
   that about 1 GiB of fixtures transits the NAS?
5. **`Conflicts=` with the D0 unit** (A5): leave it out, or add it after a test
   login with both units enabled?
6. **Token for the test instance**: copy the desktop token (fast), or create a
   fresh one with `rclone config --config ~/hd-d3-test/rclone.conf` (the
   browser OAuth flow, so there is no copy of a live token)?

## 16. Edits proposed for desktop-mode.md section 9 (to apply later)

Apply these to `homedrive/docs/design/desktop-mode.md`. Wording is final unless
the maintainer changes a decision above.

**E1. Section 9.1, replace the INI block and the paragraph that follows it**
with:

> The unit is `homedrive/linux/homedrive-desktop.service`; its full text and
> the reason for each directive are in `desktop-session.md` section 6. In
> short: `PartOf=`/`After=`/`Requisite=graphical-session.target`,
> `WantedBy=graphical-session.target` (never `default.target`),
> `Type=notify` (homedrive itself sends `READY=1` after the mount and control
> socket are up), `ExecStart=/usr/bin/homedrive mount` (a checkout install
> overrides it with a drop-in pointing at `%h/.local/bin/homedrive`),
> `TimeoutStopSec=45`, `Restart=on-failure` with `RestartSec=10` rising to
> 120 s (`RestartSteps=4`, `RestartMaxDelaySec=120`) and
> `StartLimitIntervalSec=0`. No hardening directives (setuid `fusermount3`)
> and no `RuntimeDirectory=` (homedrive creates and checks the 0700 runtime
> dir itself). The `.deb` ships it disabled in `/usr/lib/systemd/user/` and
> recommends `fuse3`.

Keep the "Linger does not need to be off" and "Checked on this host" bullets
as they are.

**E2. Section 9.2, append:**

> The file carries `X-GNOME-HiddenUnderSystemd=true`, so a systemd-managed
> session skips it and cannot start a second agent beside the unit. It is
> documented in `homedrive/docs/desktop-mount.md`, not shipped. Limits: no
> restart, no stop timeout, and the stop signal at logout depends on the
> desktop (`desktop-session.md` 6.4).

**E3. Section 9.3, "Logout" bullet, replace the first sentence through
"falls back to a lazy unmount (`fusermount3 -u -z`)" with:**

> **Logout:** SIGTERM. The agent stops the pinner and the control socket
> (≤ 2 s each), waits for open and dirty items for up to
> `shutdown.flush_timeout` (default 30 s), then unmounts. If a file is still
> open it falls back to a lazy unmount (`fusermount3 -u -z`) and waits ≤ 5 s
> for the FUSE loop. Worst case about 40 s, inside `TimeoutStopSec=45`.
> rclone counts an item that is merely open as "in use", so an open file at
> logout always costs the full flush timeout.

Keep the parenthetical about `WaitForWriters` and rclone v1.76.0. Then add a
new bullet after "Open files at logout":

> - **After a crash or SIGKILL** the kernel keeps a dead `fuse.rclone` mount.
>   The next start detects it (ENOTCONN plus `/proc/self/mountinfo`), lazily
>   unmounts it and mounts again (`desktop-session.md` 6.3, child D3.1).

**E4. Section 9.3, "Suspend" bullet, replace "Phase D3 must test suspend/resume
on this host." with:**

> Options and their costs are in `desktop-session.md` 6.7: no inhibitor (S0)
> unless the D3 checklist (test G: a FUSE read in flight at suspend) shows a
> failure; then an in-process logind delay lock (S2, child D3.4). A wrapper
> `systemd-inhibit` in `ExecStart` is rejected (it never releases early and
> breaks `Type=notify`).

Once D3.3 has run, replace this text with the measured result and the
decision.

**E5. Section 9.3, "Resume without network" bullet, append:**

> Dirty files written meanwhile upload on rclone's retry timer after the
> network returns (up to 5 min in the trial); measured again in D3 test H.

**E6. Section 10 table:** add a row
`| Runtime dir | none | $XDG_RUNTIME_DIR/home-drive/ (control.sock, desktop.json) |`.
Below the table, add:

> The D0 unit (`homedrive-desktop-rclone.service`) uses the same mount point,
> token file and cache dir as desktop mode, takes no token lock and writes no
> cache marker: disable it and move its cache aside before enabling
> `homedrive-desktop.service` (`desktop-session.md` 6.6).

**E7. Section 11, D3 bullet, replace with:**

> - **D3: session unit, suspend/resume** (#178, design
>   `desktop-session.md`). Children: D3.1 stale-mount recovery at start-up;
>   D3.2 `homedrive-desktop.service`, `.deb` packaging (`Recommends: fuse3`),
>   docs page; D3.3 live checklist run by the maintainer (logout,
>   suspend/resume, freezer probe); D3.4 sleep delay lock, only if D3.3 shows
>   a freezer problem.
