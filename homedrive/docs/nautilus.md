# Nautilus integration

The `homedrive-nautilus` package adds emblems, an optional status column and
Pin / Unpin menu entries to Files (Nautilus) for the desktop-mode mount
(`homedrive mount`). It talks only to the agent's control socket. Design:
`homedrive/docs/design/nautilus-extension.md`; code: `homedrive/nautilus/`.

It does nothing outside the mount, and it is optional: the `homedrive`
package does not depend on it or recommend it, so a headless NAS never pulls
in Nautilus and GTK.

## Install from the package

```bash
sudo apt install ./homedrive-nautilus_<version>_<arch>.deb   # pulls python3-nautilus
nautilus -q                                                  # restart Files to load it
```

Remove any copy installed for one user first ([Uninstall a copy for one
user](#uninstall-a-copy-for-one-user)): it takes precedence over the package.

The package depends on `homedrive` and `python3-nautilus` and recommends
`libnotify-bin` (pin refusals are shown with `notify-send`). Layout:

| Path | Content |
|---|---|
| `/usr/share/nautilus-python/extensions/homedrive_nautilus.py` | The extension, the only file in that directory. |
| `/usr/share/homedrive/nautilus/*.py` | `hd_base.py`, `hd_engine.py`, `hd_model.py`, `hd_post.py`. |
| `/usr/share/icons/hicolor/scalable/emblems/emblem-homedrive-*.svg` | Seven emblems: issue, conflict, upload, download, pinned, cached (a blue check box: "Available offline"), offline. |

nautilus-python imports every `.py` in the extension directory, so nothing
from `lib/` may be installed there. The extension finds its modules in
`/usr/share/homedrive/nautilus`, or in the directory named by
`HOMEDRIVE_NAUTILUS_LIB`.

## Install for one user (no root)

From a checkout, with `python3-nautilus` already installed:

```bash
ext=~/.local/share/nautilus-python/extensions
lib=~/.local/share/homedrive/nautilus
icons=~/.local/share/icons/hicolor/scalable/emblems
mkdir -p "$ext" "$lib" "$icons"
install -m 0644 homedrive/nautilus/homedrive_nautilus.py "$ext/"
install -m 0644 homedrive/nautilus/lib/*.py "$lib/"
install -m 0644 homedrive/nautilus/icons/*.svg "$icons/"
```

Then make the extension find its modules: start Nautilus with
`HOMEDRIVE_NAUTILUS_LIB=${HOME}/.local/share/homedrive/nautilus` (for example
in `~/.config/environment.d/homedrive.conf`, which does not expand `~`; then
log in again), and run
`nautilus -q`.

GTK 4 searches `~/.local/share/icons` before `/usr/share/icons` (seen on
GNOME 50, 2026-12-11; design A3), so these emblems win over the packaged ones.

### Uninstall a copy for one user

```bash
rm -f ~/.local/share/nautilus-python/extensions/homedrive_nautilus.py
rm -rf ~/.local/share/homedrive/nautilus
rm -f ~/.local/share/icons/hicolor/scalable/emblems/emblem-homedrive-*.svg
rm -f ~/.local/share/icons/hicolor/icon-theme.cache        # stale after the line above; GTK scans without it
nautilus -q
```

Also drop `HOMEDRIVE_NAUTILUS_LIB` from `~/.config/environment.d/` if you set it
there. Do not skip the icon cache: if `gtk-update-icon-cache` ever ran on that
folder, its cache still lists the deleted emblems. GTK then looks for them in
your home folder, finds no file and draws a grey placeholder triangle instead
of the emblem, even with the package installed.

## Package dependency

The package depends on `homedrive (>= 0.1.0)`. Design 6.10 asks for an exact
version match; that needs a templated `dependencies` entry in goreleaser, which
is not documented. Tighten it if the CI snapshot job shows the template expands.

## Limitations

- If the agent's `runtime_dir` is overridden, Nautilus must be started with
  the same `HOMEDRIVE_RUNTIME_DIR`, or the extension cannot find the agent
  (design Q17).
- Nautilus cannot reload extensions: restart it with `nautilus -q` after an
  install or upgrade.
- The status column is off by default; enable it in the Files column chooser.
- A file added on Drive (not through the mount) appears in an open Files
  window only after a refresh (F5) or on re-entering the folder: a FUSE mount
  sends Files no change notifications. Files written through the mount appear
  at once.
- The download emblem means "waiting to download" for a pin (the pinner's
  queue). Opening or reading an unpinned file shows no download emblem
  (design Q6; a live "downloading" state is deferred, design C3).
- The mount root has no HomeDrive menu. A cleanly stopped agent unmounts, so
  the "agent not running" item only shows inside a mount left behind by an
  agent that died; after a stop, the root shows the offline emblem. After a
  long outage the extension may take up to 30 s to notice a restarted agent
  (retry back-off).
- After an agent restart, a window that was showing a very large folder
  reloads it through the new mount: Files showed "loading" for about 40 s on
  a 10,000-file folder (Nautilus 50.2.2), with the extension idle. Do not
  force-quit it.

## Manual test checklist

Nautilus cannot be driven from the Python tests, so a maintainer runs this
list on a desktop (Ubuntu 26.04, Nautilus 50.2.2 is the reference). It needs
the full campaign branch: the agent-side pin, status and change endpoints
land in #219 to #221.

**Use only an isolated desktop-mode instance**, set up per
`homedrive/docs/live-testing.md`. Never touch a live agent.

### Setup

1. Build the campaign branch into a scratch directory.
2. Give the instance its own: OAuth token file, mount point, `state_dir`,
   `runtime_dir`, cache dir, and a scratch Drive folder as `remote`.
3. Install the extension and icons (package or per-user steps above).
4. `nautilus -q`, then start Files from a shell with
   `HOMEDRIVE_RUNTIME_DIR=<the instance's runtime_dir>` (and
   `HOMEDRIVE_NAUTILUS_LIB` for a per-user install). Optionally add
   `HOMEDRIVE_NAUTILUS_DEBUG=1` and read its output.
5. Start the instance (`homedrive mount ...`) and open the mount in Files.

### Checks carried over from the spike (unverified so far, PR #227)

- [ ] **A0.** A file inside the FUSE mount reaches the extension with the
      `file://` scheme, and `get_path()` returns its path under the mount.
      Items in the mount show state.
- [ ] **State updates while Nautilus is idle.** With no window activity, stop
      the agent: the menu turns to "agent not running" within a few seconds;
      start it: state returns without a click (#236).
- [ ] **Every emblem renders at list and grid size** (16 px and larger):
      issue, conflict, upload, download, pinned, cached, offline. Download
      shows only while a pin waits to fetch a file (pin an uncached file);
      issue needs a retrying upload, so checking its icon by eye is enough. Upload
      and download share a colour and differ only by arrow direction, so
      check the direction. A missing icon only logs a `g_warning`, so check each one by eye.
- [ ] **`notify-send` from inside Nautilus** shows a notification (trigger a
      pin refusal, see item 4).
- [ ] **Idle behaviour on a 10,000-file folder.** `top` shows Nautilus idle
      once the listing settles, with no steady wake-ups from the extension.

### Design section 10 list

1. A0 holds: items in the mount get state.
2. Every emblem renders.
3. No menu or column value appears in `~`, a NAS `local_root` or `/tmp`. The
   mount root entry shows only the offline emblem, and only while the agent
   is down.
4. Pin and Unpin work for single and multiple selections. A refusal shows its
   numbers, both in the notification and in the menu. An inherited pin shows
   "Pinned via".
5. A write then close shows "Waiting to upload" within about 2.5 s, and the
   emblem clears after the upload.
6. With the agent stopped, the mount root shows the offline emblem (an agent
   that died without unmounting shows one "not running" item instead). After
   a restart, state returns within about 30 s without restarting Nautilus.
7. A 10,000-file folder scrolls without stutter, and Nautilus is idle
   afterwards.
8. The column is off by default and empty outside the mount.
9. A `.old.1` sibling makes both files show conflict.

### Clean up

Stop the instance, unmount, `rclone purge` the scratch Drive folder, remove
the scratch directories, and uninstall the extension if it was a test copy
([Uninstall a copy for one user](#uninstall-a-copy-for-one-user)).
