# Desktop mode: `homedrive mount` as a session service

`homedrive mount` mounts your Google Drive on `~/HomeDrive`, fetches files when
you open them and keeps them in a local cache. The user unit
`homedrive-desktop.service` runs it while you are logged in to a graphical
session and stops it at logout.

This is not NAS mode (`homedrive.service`, a two-way sync of a local folder),
and it replaces the interim `rclone mount` unit described in
[desktop-rclone-mount.md](desktop-rclone-mount.md). Design:
[design/desktop-session.md](design/desktop-session.md).

## Prerequisites

- A desktop session that starts `graphical-session.target` (recent GNOME, KDE
  Plasma 6). On other desktops use the [autostart fallback](#autostart-fallback).
- `fuse3`, which provides the setuid `fusermount3`. The `.deb` recommends it,
  so `apt install ./homedrive_*.deb` pulls it in; `dpkg -i` does not.
- `~/HomeDrive` absent or empty.
- Enough disk for the cache (`cache.max_size` in `desktop.yaml`).

## Install

From the `.deb`:

```bash
sudo apt install ./homedrive_<version>_<arch>.deb
systemctl --user daemon-reload
```

The package puts the unit in `/usr/lib/systemd/user/` and leaves it disabled.
Installing it starts nothing, for any user. An install, upgrade or downgrade
restarts `homedrive-desktop.service` for every user whose manager is running
and has the unit running (a stopped or disabled unit stays stopped), so the
new binary takes over at once. The restart drops the mount for a few seconds:
files open in applications get errors until it is back. Files you saved that
had not reached Drive yet stay in the cache and upload afterwards. If the
restart fails, the package prints a warning and you restart it yourself
(`systemctl --user restart homedrive-desktop.service`). `homedrive-nautilus`
is not restarted; run `nautilus -q` to load a new extension.

From a checkout, see [Checkout install](#checkout-install).

## Supported platforms

Debian 12 and Ubuntu 24.04 or later. The package declares no minimum systemd
version. The postinst restart waits for each user's unit to stop (up to 45 s per
user while uploads flush) so that a failure is visible.

## Token

The token file is private to homedrive: never `~/.config/rclone/rclone.conf`,
and never the token file of another running instance. Two processes refreshing
one file race each other, and `homedrive mount` refuses to start when it finds
the file locked or when it is NAS mode's `rclone_config`.

```bash
mkdir -p ~/.config/homedrive
rclone config --config ~/.config/homedrive/rclone.conf   # create a Drive remote named "gdrive"
chmod 600 ~/.config/homedrive/rclone.conf
```

Use your own OAuth client id (see [oauth-troubleshooting.md](oauth-troubleshooting.md)).

## Configuration

`~/.config/homedrive/desktop.yaml` is optional. Every key has a default, and a
missing file means all defaults. A minimal file:

```yaml
remote: "gdrive:"          # the Drive root; "gdrive:sub/folder" mounts a subfolder
mount_point: ~/HomeDrive
cache:
  max_size: 20GiB
shutdown:
  flush_timeout: 30s       # see "Stop budget" before raising it
```

Other keys, for example: `token_file`, `nas_config`, `state_dir`, `runtime_dir`,
`poll_interval`, `cache.dir`, `cache.max_size_percent`, `cache.max_age`,
`cache.min_free_space`, `cache.poll_interval`. The agent finds the paths below from the environment of the
systemd user manager, not from your shell:

| What | Default |
|---|---|
| Token file | `$XDG_CONFIG_HOME/homedrive/rclone.conf` |
| Cache | `$XDG_CACHE_HOME/home-drive` |
| State | `$XDG_STATE_HOME/home-drive` |
| Runtime dir (control socket) | `$XDG_RUNTIME_DIR/home-drive` |

If you set `XDG_CONFIG_HOME`, `XDG_CACHE_HOME` or `XDG_STATE_HOME` in
`~/.bashrc`, the unit does not see it, so an agent started from a terminal and
one started by the unit would use different directories. Set them in
`~/.config/environment.d/10-xdg.conf` (`KEY=value` lines, read at login), or
name the paths in `desktop.yaml`.

## Start and stop

Run these from a terminal inside the graphical session. The unit has
`Requisite=graphical-session.target`, so a start from SSH or a text console is
refused.

```bash
systemctl --user enable --now homedrive-desktop.service   # start now and at every login
systemctl --user status homedrive-desktop.service
journalctl --user -u homedrive-desktop.service -f
systemctl --user disable --now homedrive-desktop.service  # stop now, not at the next login
```

`enable` links the unit under `graphical-session.target.wants/`; it is not
started at boot, and not by linger. `Type=notify` means `start` returns once the
mount and the control socket are up.

If the agent exits (bad token, non-empty mount point, no network at start), the
unit restarts it, with a delay that rises in four steps from 10 s to 120 s
(about 10, 19, 35, 65, then 120 s), with no restart limit. After a crash, a dead FUSE mount can stay on the mount point;
recovering it at start-up is issue #274. Until then, clear it by hand with
`fusermount3 -u -z ~/HomeDrive`.

## Stop budget

At logout or `systemctl stop`, systemd sends SIGTERM and the agent:

1. closes the control socket (up to 4 s: pinner 2 s, control server 2 s);
2. flushes pending uploads, for at most `shutdown.flush_timeout` (30 s), and
   only while an item is dirty: queued or uploading, or marked dirty in the
   cache metadata, which covers a file open for write after its first write.
   A file held open read-only is not waited for;
3. unmounts, lazily (`fusermount3 -u -z`) if a file is still open, then waits up
   to 5 s for the FUSE loop.

The worst case is about 40 s (a dirty item that does not upload in time), inside
`TimeoutStopSec=45`. A file that is only held open does not delay the flush: the
unmount then falls back to a lazy unmount, about 6 s in the worst case. Dirty
files not uploaded by then stay in the cache and upload at the next start; the
log line "uploads still pending at flush timeout" carries the counts (`dirty_metadata`, `dirty_queued`, `dirty_in_progress`, `held_open`), never file names. A file still open for write when the flush times out, or a killed process, can later upload stale bytes (#314). If you raise `shutdown.flush_timeout`, raise
`TimeoutStopSec` to at least `flush_timeout` + 15 s with a drop-in.

## Drop-ins

Do not edit the unit file: a package upgrade replaces it. Override it with a
drop-in, which survives upgrades:

```bash
systemctl --user edit homedrive-desktop.service
```

```ini
[Service]
TimeoutStopSec=75
```

An empty `ExecStart=` line clears the packaged command before you set another.

## Checkout install

The unit's `ExecStart` is `/usr/bin/homedrive`. For a binary built from a
checkout, install the unit and point it at your binary with a drop-in:

```bash
go build -o ~/.local/bin/homedrive ./homedrive/cmd/homedrive
mkdir -p ~/.config/systemd/user
cp homedrive/linux/homedrive-desktop.service ~/.config/systemd/user/
systemctl --user edit homedrive-desktop.service
```

```ini
[Service]
ExecStart=
ExecStart=%h/.local/bin/homedrive mount
```

```bash
systemctl --user daemon-reload
systemctl --user enable --now homedrive-desktop.service
```

Do not change `ExecStart=` in the copied unit itself: the next time you copy
the unit from the checkout after an update, the edit is lost.

## Switching from the D0 `rclone mount` unit

Both units mount `~/HomeDrive` and use the same cache directory and token file,
so only one may run. `homedrive mount` refuses to start when the mount point,
the token or an unmarked cache is in use. The D0 unit has the opposite risk: if
it started after `homedrive mount` had used the cache, rclone would re-queue the
dirty files and upload them without homedrive's conflict check. The D0 unit
therefore carries an `ExecCondition=` that skips it (shown as "skipped" in
`systemctl --user status`, not as failed) while the cache has the
`.homedrive-cache.json` marker that `homedrive mount` writes.

To switch:

1. Wait until no file is dirty. This prints nothing when the cache is clean:
   `grep -rlE '"Dirty": true' "${XDG_CACHE_HOME:-$HOME/.cache}/home-drive/vfsMeta"`
2. `systemctl --user disable --now homedrive-desktop-rclone.service`
3. Move the D0 cache aside, since it has no marker:
   `mv "${XDG_CACHE_HOME:-$HOME/.cache}/home-drive" "${XDG_CACHE_HOME:-$HOME/.cache}/home-drive.d0"`
   (or set `cache.dir` in `desktop.yaml` to another directory). Files are
   downloaded again on first use.
4. Keep `~/.config/homedrive/rclone.conf`: it is the default token file.
5. From a terminal in the graphical session:
   `systemctl --user daemon-reload && systemctl --user enable --now homedrive-desktop.service`

To go back, disable the new unit, then enable the D0 unit; move the cache aside
first if `homedrive mount` has used it.

## Autostart fallback

On a desktop that does not start `graphical-session.target`, use an XDG
autostart entry instead of the unit:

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

`X-GNOME-HiddenUnderSystemd=true` makes `systemd-xdg-autostart-generator` skip
the entry, so having both the file and the unit cannot start two agents. This
is from the generator's man page and has not been tested here.

Limits: no restart after a crash, no stop timeout, and the signal sent at logout
depends on the desktop. Only SIGTERM and SIGINT trigger the flush; whether your
desktop sends one has not been established.

## Google files

Google Docs, Sheets, Slides and Drawings are not files on Drive: they have no
bytes to read. In the mount each one appears as a small link file that opens the
document in your browser (the same way Google's own desktop client shows them):

| Google file | Shown as |
|---|---|
| Doc | `<name>.gdoc.html` |
| Sheet | `<name>.gsheet.html` |
| Slides | `<name>.gslides.html` |
| Drawing | `<name>.gdraw.html` |
| Form | `<name>.gform.html` |
| Site | `<name>.gsite.html` |
| My Maps | `<name>.gmap.html` |
| any other Google type (Apps Script, ...) | `<name>.glink.html` |

`<name>` is the Google file's name; no `.docx` or `.xlsx` is added. The content
is a few hundred bytes of HTML that redirects to docs.google.com, so a
double-click opens it in the browser (what your file manager does with an
`.html` file depends on its settings). The file is what is on Drive, not a copy:

- **Rename** `Mercer.gdoc.html` to `Notes.gdoc.html` renames the Doc to `Notes`.
  **Move** it to another folder to move the Doc. Keep the suffix: a rename that
  drops or changes it (`Mercer.txt`, `Mercer.gsheet.html`) is refused with
  "Operation not permitted".
- **Delete** sends the Google file to the Drive trash.
- **Writing** to a link file is refused: Drive cannot turn bytes into a Google
  file. The editor may save without complaint, because the mount only learns of
  the refusal when it uploads; `homedrive desktop status PATH` then reports a failed
  transfer for it. Copying a link file, and creating any file whose name ends in one of
  the suffixes above, are refused for the same reason.
- If an ordinary file on Drive already has the name a Google file would be shown
  under (a real `Mercer.gdoc.html` next to the Doc `Mercer`), the ordinary file
  keeps its name and the Doc is shown as `Mercer.link.html`. If that name is
  taken too, the Doc is left out of the listing and the log says so.
- Pinning, the pin limit and the file-manager extension treat link files as
  ordinary small files.
- The mount lists only the Google types the rclone Drive backend can export;
  forms, sites and My Maps may not appear (see
  [the design](design/desktop-guardfs.md), section 5.9).
- NAS mode is unchanged: it skips Google files (#208).

### Icons

The `homedrive` package installs `/usr/share/mime/packages/homedrive.xml`, which
gives each suffix its own MIME type (`application/x-homedrive-gdoc`, `-gsheet`,
`-gslides`, `-gdraw`, `-gform`, `-gsite`, `-gmap`, `-glink`). File managers
then show a document, spreadsheet, presentation or drawing icon instead of the
generic HTML one; forms, sites, maps and other types keep the HTML icon. Each
type is a subclass of `text/html`, so the default application for `text/html`
(the browser) still opens the file. The package's glob weight is 90, above the
80 that shared-mime-info gives `*.html`. Installing the `.deb` refreshes the
MIME database through the `shared-mime-info` dpkg trigger; no manual step is
needed. A checkout install has to copy the file and run `update-mime-database`
itself.

If you tried a copy of this file under `~/.local/share/mime/packages/`, remove it
and run `update-mime-database ~/.local/share/mime` before installing the package.

#### Google's own icons (optional, per user)

The package cannot ship Google's Docs, Sheets or Slides icons: they are Google
trademarks. `homedrive/scripts/google-icons.py` downloads them from the Drive
icon service onto your machine, for your own desktop only:

```sh
python3 -I homedrive/scripts/google-icons.py install   # then F5 in Files
python3 -I homedrive/scripts/google-icons.py remove
```

It covers every suffix except `.glink.html`, which keeps the HTML icon. GTK
tries all the icon names of a file type in one theme before it moves to the
next theme, so an icon in `~/.local/share/icons/hicolor` would lose to your
theme's generic office icon. The script therefore writes into your copy of the
first theme in your icon theme's chain that has `NxN/mimetypes` folders (for
Yaru: `~/.local/share/icons/Yaru/{16x16,32x32,48x48,256x256}/mimetypes`). Run
`install` again after changing icon theme. A theme that only has small mimetype
folders, such as Adwaita (16 px only), shows the 16 px icon scaled up.

## What a move or rename costs

Moving or renaming a file in the mount is two serial Drive calls for rclone: one to see
whether the destination name exists, one to move the file. Measured on 0.2.0~rc4 that
was 1 to 2 s per file (one HTTPS round trip to the Drive API was 0.24 to 0.54 s from the
same host), so a selection moved in the file manager, which moves files one at a time,
takes seconds.

From 0.2.0~rc5 the first call is skipped when homedrive already knows the answer: the
destination folder was listed through the mount within the last minute, the name is not in that listing, nothing was reported or written
in the folder since, the Drive change poll (`poll_interval`, 30 s by default) is
running, and Drive is reachable. The move then costs one Drive call. In every other case
it costs two, as before. The saving on real Drive is expected to be about half the time
per file; it has not been measured yet.

Trade-off: if someone else creates a file with the same name in that folder on Drive
within the last few seconds and the poll has not reported it yet, the move succeeds and
Drive holds two files with that name (Drive allows it). This window existed before, for
the few hundred milliseconds between the two calls. It is now as long as the listing is
old: about the poll interval (30 s) while the poll works, 1 minute at most. The
1-minute cap is the maintainer's choice: a failed Drive change poll drops that
interval's changes without a trace, so the age of the listing is the real limit. Design details and
memory bounds (under 1 MB for typical names): [`design/desktop-guardfs.md`](design/desktop-guardfs.md)
section 5.10.

## Suspend and resume

No unmount happens at suspend. Whether the kernel freezer copes with a task
blocked in a FUSE request while the agent is frozen is not yet measured; the
[live checklist](design/desktop-session-checklist.md) covers it, and the results
will be added here.

## Limits

- The unit has no hardening directives: `fusermount3` is setuid, and
  `NoNewPrivileges=` and the options that imply it would break the mount.
- Without network, files not yet cached fail with `EIO` after the bounded
  timeouts; cached files keep working and new writes are queued.
