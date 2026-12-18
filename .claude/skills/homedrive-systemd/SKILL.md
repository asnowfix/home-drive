---
name: homedrive-systemd
description: Linux packaging conventions for homedrive — templated systemd unit, /etc/default loading, sysctl tuning at install, logrotate, and hardening directives. Apply when modifying anything in homedrive/linux/.
---

# homedrive Linux packaging

## Templated unit file

`linux/homedrive@.service` is templated by user (`%i`). Config is per-user
XDG (`~/.config/homedrive/config.yaml`, resolved by the binary itself via
`os.UserConfigDir()` — see `defaultConfigPath()` in `cmd/homedrive/main.go`),
**not** a shared `/etc/homedrive/config.yaml`. This file is the source of
truth; keep it in sync with `linux/homedrive@.service`:

```ini
[Unit]
Description=homedrive sync agent for %i
Documentation=https://github.com/asnowfix/home-drive/blob/main/homedrive/README.md
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
Type=simple
User=%i
Group=%i
EnvironmentFile=/etc/default/homedrive
EnvironmentFile=-/etc/default/homedrive.%i
ExecCondition=/bin/sh -c 'test -f $(getent passwd %i | cut -d: -f6)/.config/homedrive/config.yaml'
ExecStart=/usr/bin/homedrive run
ExecReload=/bin/kill -HUP $MAINPID
Restart=on-failure
RestartSec=60
StateDirectory=homedrive/%i
LogsDirectory=homedrive/%i

# Hardening — keep these
ProtectSystem=strict
ProtectHome=read-only
PrivateTmp=true
NoNewPrivileges=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true

LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
```

`ExecStart` omits `--config` on purpose: the binary resolves the per-user
config path itself, which sidesteps the `%h` systemd specifier (it resolves
to `/root` in system units regardless of `User=`). `ExecCondition` gates
startup on that same path so a missing config fails fast with a clear
`systemctl status` reason instead of a crash-restart loop.
`StateDirectory=`/`LogsDirectory=` (not `postinst.sh`) create
`/var/lib/homedrive/<user>/` and `/var/log/homedrive/<user>/`, owned by that
user, at service start.

`StartLimitIntervalSec=0` lives in `[Unit]`, not `[Service]` — that's where
`StartLimit*=` has been since systemd 230; putting it in `[Service]` is
silently ignored (`systemd-analyze verify` will say "Unknown key name").
It disables systemd's restart-rate trip entirely, so the unit can never end
up permanently `inactive (dead)` while still `enabled` (#88). `RestartSec=60`
(not the systemd default of ~100ms nor the previous 10s) is the matching
half: a crash-looping agent — e.g. a bad Drive credential, which fails in
under a second — retries once a minute instead of hammering Drive's OAuth
endpoint. This also means an ordinary transient crash now takes up to 60s to
recover instead of 10s, which is a deliberate trade (local disk stays the
source of truth regardless of restart latency), not a regression.

Activation (requires `~/.config/homedrive/config.yaml` to already exist for
that user — see "Configuration" in `homedrive/README.md`):
```sh
sudo systemctl enable --now homedrive@fix.service
```

## User unit (`linux/homedrive.service`, #124)

Additive per-user variant for `systemctl --user` (installed by
`make install-user`; no sudo in any user-mode target). Same restart policy
(`StartLimitIntervalSec=0` in `[Unit]`, `RestartSec=60`, no `RestartSteps=`),
`WantedBy=default.target`, `ExecStart=%h/.local/bin/homedrive run`. Hardening
is deliberately only `NoNewPrivileges=true`: on systemd 259 the
`Protect*`/`PrivateTmp` set is a silent no-op unprivileged and
`ProtectKernelModules=` fails the unit (218/CAPABILITIES). Do not re-add a
directive without verifying it with a throwaway `systemd-run --user` unit
that checks the effect, not just that it starts (`systemd-analyze verify`
passing proves nothing about effect). Behaviour on the NAS's systemd 252 is
unverified; re-check when it first runs the user unit. No `StateDirectory=`: paths
come from the config. The Makefile refuses user-mode start/install while the
system unit is active or enabled.

## Desktop user unit (`linux/homedrive-desktop.service`, #275)

User unit for `homedrive mount`, shipped disabled in
`/usr/lib/systemd/user/` by the `homedrive` `.deb` (mode 0644, not a
conffile; `Recommends: fuse3`). `WantedBy=graphical-session.target`, never
`default.target`; `Requisite=`/`PartOf=`/`After=graphical-session.target`;
`Type=notify` (homedrive sends `READY=1`); `ExecStart=/usr/bin/homedrive mount`;
`TimeoutStopSec=45`; `RestartSec=10` rising to 120 s (`RestartSteps=4`,
`RestartMaxDelaySec=120`, systemd 254+); `StartLimitIntervalSec=0`. Design:
`homedrive/docs/design/desktop-session.md`.

**No hardening directives, unlike the NAS user unit above.** `fusermount3` is
setuid, so `NoNewPrivileges=true` breaks mount and unmount, and in a user
manager `SystemCallFilter=`, `SystemCallArchitectures=`, `RestrictNamespaces=`,
`MemoryDenyWriteExecute=`, `LockPersonality=`, `RestrictRealtime=` and
`RestrictAddressFamilies=` imply it. If `Protect*`/`Private*` ever took
effect, the mount would sit in a private namespace invisible to Nautilus. Do
not add any of them. CI greps for the main ones. Also no `ExecStop=` (SIGTERM does the
flush and unmount) and no `RuntimeDirectory=` (systemd's default mode 0755 fails
the agent's 0700 check, and removing the dir at stop deletes `desktop.json`).
`TimeoutStopSec` must stay above `shutdown.flush_timeout` + 11 s.

`postinst.sh` never enables or starts a user unit (no `systemctl --global
enable`); users run `systemctl --user daemon-reload` themselves. It does
`try-restart` the unit in each running user manager on `configure` (#304, see
"postinst.sh" below).
Docs send checkout users to a drop-in (`systemctl --user edit`), never to an
edit of the unit. The D0 unit (`homedrive-desktop-rclone.service`) has an
`ExecCondition=` that skips it when the homedrive cache marker exists; keep it.

## MIME types for Google link files (`linux/homedrive.xml`, #305)

Shipped by the `homedrive` `.deb` (not `homedrive-nautilus`) as
`/usr/share/mime/packages/homedrive.xml`, mode 0644, not `type: config`. One
`application/x-homedrive-g*` type per link suffix (`.gdoc.html`, `.gsheet.html`,
`.gslides.html`, `.gdraw.html`, `.gform.html`, `.gsite.html`, `.gmap.html`,
`.glink.html`), each `<sub-class-of type="text/html"/>` so the browser stays the
default application. The glob weight must stay at 90: shared-mime-info gives
`*.html` weight 80 and a lower weight loses. `postinst.sh` needs no
`update-mime-database` call: `shared-mime-info` has a dpkg file trigger on
`/usr/share/mime/packages`. Keep the suffix list in step with the link-file
names the mount produces.

## /etc/default loading rules

- `/etc/default/homedrive` — global, loaded for every instance. Required.
- `/etc/default/homedrive.<user>` — per-user override. Optional, hence
  the `-` prefix in `EnvironmentFile=-`.
- Both files contain only shell variables (no logic).
- **No config-path variable lives here.** Rich config is always
  `~/.config/homedrive/config.yaml`, resolved by the binary itself; do not
  reintroduce a `HOMEDRIVE_CONFIG` env var or an `/etc/homedrive/` path.

Sample `/etc/default/homedrive`:
```sh
HOMEDRIVE_LOG_LEVEL=info
HOMEDRIVE_LOG=stderr
```

## sysctl at install (NOT in unit file)

Do **not** put sysctl tuning in the systemd unit. Apply it at package
install time via `linux/postinst.sh`:

```sh
install -m 0644 99-homedrive-inotify.conf /etc/sysctl.d/
sysctl --system
```

`linux/99-homedrive-inotify.conf`:
```
fs.inotify.max_user_watches=524288
fs.inotify.max_user_instances=512
```

Reasons:
1. sysctl is host-wide; the unit file is per-instance.
2. The unit file may run before `/etc/sysctl.d/` is applied at boot.
3. Users on shared hosts can audit `/etc/sysctl.d/` separately.

## logrotate

`linux/homedrive.logrotate` → installed to `/etc/logrotate.d/homedrive`.
Note the glob: each user instance logs to its own
`/var/log/homedrive/<user>/audit.jsonl` (via `LogsDirectory=homedrive/%i`),
so the pattern must match all of them, and `copytruncate` is used instead of
a reload hook since there's no single PID to signal:

```
/var/log/homedrive/*/audit.jsonl {
    weekly
    rotate 12
    compress
    delaycompress
    missingok
    notifempty
    copytruncate
}
```

Weekly rotation, keep 12 (~3 months of audit history).

## postinst.sh (idempotent)

```sh
#!/bin/sh
set -e
# Per-user config lives at ~/.config/homedrive/config.yaml.
# Per-user state/log dirs are created by systemd at service start
# via StateDirectory=homedrive/%i and LogsDirectory=homedrive/%i.
# Apply inotify sysctl (file already placed by the package).
sysctl --system
systemctl daemon-reload
```

On `configure` only (dpkg passes it for install, upgrade and downgrade; the
maintainer decided on 2026-12-11 that all three restart running services), it
then restarts what is running (#304):

```sh
systemctl try-restart 'homedrive@*.service'
# per running user manager (loginctl list-users, systemctl is-active user@UID.service):
runuser -u USER -- env XDG_RUNTIME_DIR=/run/user/UID systemctl --user daemon-reload
runuser -u USER -- env XDG_RUNTIME_DIR=/run/user/UID systemctl --user try-restart homedrive-desktop.service
```

- `try-restart`, so a stopped or disabled unit stays stopped.
- Only the `homedrive@*.service` pattern on the system side: a pattern that
  matches nothing exits 0, but a named unit that does not exist fails with
  "Unit ... not found" and prints a false warning. The user unit
  `homedrive.service` (`make install-user`) runs `~/.local/bin/homedrive`, not
  the package binary, so the postinst does not restart it.
- Reload each user manager before its restart: the root `daemon-reload` does
  not reach user managers, which otherwise keep the unit file loaded before
  the upgrade ("changed on disk").
- `runuser`, not `systemctl --user -M USER@`: `-M` needs systemd 248. One
  path for every version; no minimum systemd version is declared in the
  package. Supported platforms (maintainer, 2026-12-14): Debian 12 and
  Ubuntu 24.04 or later.
- The restart blocks (no `--no-block`): failures stay visible.
- A failed restart prints `WARNING` on stderr and never fails the script (set
  -e is on; a failed postinst leaves the package half-configured).
- Never restart `homedrive-nautilus`/Nautilus (no extension reload;
  `nautilus -q` closes windows). `nautilus-postinst.sh` only prints a hint.
- A desktop stop waits for the upload flush, up to 45 s per user
  (`TimeoutStopSec`).
- Tested without touching the host: `linux/postinst_test.go` runs the script
  under `sh` with a PATH holding only recording stubs. Keep it that way; never
  run the real postinst or systemctl in a test.

Must be idempotent — running it twice should not error. Notably absent:
no `/etc/homedrive` directory creation (config is per-user, created by the
user/operator, not by the package) and no manual `/var/lib`/`/var/log`
directory creation (systemd's `StateDirectory=`/`LogsDirectory=` do that).

## File ownership

| Path | Owner | Mode | Notes |
|---|---|---|---|
| `~/.config/homedrive/config.yaml` | `<user>`:`<user>` | 0600 | per-user config, created by the user/operator, not the package |
| `/etc/default/homedrive` | root:root | 0644 | systemd env |
| `/etc/default/homedrive.<user>` | root:`<user>` | 0640 | per-user env |
| `/var/lib/homedrive/<user>/` | `<user>`:`<user>` | 0750 | state DB, created by systemd `StateDirectory=` |
| `/var/log/homedrive/<user>/` | `<user>`:`<user>` | 0750 | audit log, created by systemd `LogsDirectory=` |

Each instance's state DB and audit log are owned by that instance's own
user — `StateDirectory=`/`LogsDirectory=` create and `chown` them
automatically, so there is no shared/root-owned data directory to reconcile
across instances.

## Verification on Pi

After install:
```sh
systemctl status homedrive@$(whoami)
journalctl -u homedrive@$(whoami) -f
curl http://127.0.0.1:6090/healthz
sysctl fs.inotify.max_user_watches  # should be 524288
```

## What NOT to do

- Don't put credentials in `/etc/default/homedrive`. They go in
  `~/.config/rclone/rclone.conf` owned by the user.
- Don't run as root. `User=%i` is mandatory.
- Don't relax `ProtectSystem=strict`. `StateDirectory=`/`LogsDirectory=`
  already grant write access to their own per-user paths; add further
  `ReadWritePaths=` explicitly if a new writable path is ever needed.
- Don't reintroduce a shared `/etc/homedrive/config.yaml` or a
  `HOMEDRIVE_CONFIG` env var — config is per-user XDG, resolved by the
  binary itself (§ "Templated unit file" above).
- Don't add `--config` to `ExecStart` — it would require the `%h` systemd
  specifier, which resolves to `/root` in system units regardless of
  `User=`.
