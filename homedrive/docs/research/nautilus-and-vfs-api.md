# Nautilus extension and rclone vfs: API facts for the desktop-mode file-manager design

## What was asked

Ground the design of a Nautilus (GNOME Files) extension for homedrive desktop mode (issue asnowfix/home-drive#153). Part A covers nautilus-python on Nautilus 50 (Ubuntu 26.04, GNOME 50). Part B covers which parts of the rclone v1.76.0 `vfs` package homedrive can reach from the `*vfs.VFS` it already holds. This file records facts with sources. It proposes no design, apart from the short "Implications" list at the end.

## How to read this file

- **VERIFIED**: read in source, docs, or a command output quoted below.
- **INFERRED**: a conclusion from verified facts. Not run or tested.
- **UNKNOWN**: not established from the sources read. Each UNKNOWN says what was not checked.

Source labels:

| Label | What it is | Where it came from |
|---|---|---|
| NP-SRC | nautilus-python 4.1.0 source (`nautilus-python-4.1.0/...`) | `http://fr.archive.ubuntu.com/ubuntu/pool/universe/n/nautilus-python/nautilus-python_4.1.0.orig.tar.xz`, extracted to the session scratchpad. Upstream is `https://gitlab.gnome.org/GNOME/nautilus-python`, which I did not fetch directly. |
| NP-DEB | `python3-nautilus_4.1.0-1build1_amd64.deb`, extracted with `dpkg-deb -x` (not installed) | Ubuntu pool |
| NAU-SRC | Nautilus 50.2.2 source (`nautilus-50.2.2/...`) | `http://fr.archive.ubuntu.com/ubuntu/pool/main/n/nautilus/nautilus_50.2.2.orig.tar.xz`. Ubuntu tarball, not GNOME GitLab. |
| NAU-GIR | `Nautilus-4.1.gir` from `libnautilus-extension-dev_50.2.2-0ubuntu0.2_amd64.deb`, and `Nautilus-4.1.typelib` from `gir1.2-nautilus-4.1_50.2.2-0ubuntu0.2_amd64.deb` | Ubuntu pool, `dpkg-deb -x` |
| RCLONE | `/home/fix/go/pkg/mod/github.com/rclone/rclone@v1.76.0/...` | Local module cache (`go env GOMODCACHE` = `/home/fix/go/pkg/mod`). `homedrive/go.mod:10` pins `github.com/rclone/rclone v1.76.0`. |
| NC | Nextcloud desktop `shell_integration/nautilus/syncstate.py` | `https://raw.githubusercontent.com/nextcloud/desktop/master/shell_integration/nautilus/syncstate.py`, curl. Not pinned to a commit. |
| GTK-THR | GTK 4 threading page | `https://docs.gtk.org/gtk4/section-threading.html` (WebFetch) |
| FDO-ICON | freedesktop icon theme spec | `http://specifications.freedesktop.org/icon-theme/latest/` (WebFetch; the https URL redirects here) |
| GIO-NOTIF | `g_application_send_notification` | `https://docs.gtk.org/gio/method.Application.send_notification.html` (WebFetch) |

## When I looked and what was installed

- Research date: 2026-12-02 (about 07:57 UTC).
- Host: Ubuntu 26.04.1 LTS (`/etc/os-release`).
- `apt-cache policy nautilus`: installed `1:50.2.2-0ubuntu0.2`. `nautilus --version` printed `GNOME nautilus 50.2.2` (VERIFIED; run once). That run also printed init lines for the installed `nautilus-dropbox` extension, so extension modules load even for `--version`. I did not repeat it.
- `apt-cache policy python3-nautilus`: `Installed: (none)`, `Candidate: 4.1.0-1build1` (VERIFIED). `gir1.2-nautilus-4.1` is not installed; its candidate is `1:50.2.2-0ubuntu0.2`. `libnautilus-extension4` is installed at `1:50.2.2-0ubuntu0.2`. Nothing was installed.
- `libnotify-bin` 0.8.8-1 is installed; `command -v notify-send` gives `/usr/bin/notify-send` (VERIFIED).
- `gsettings get org.gnome.desktop.interface icon-theme` gives `'Yaru-prussiangreen'` (VERIFIED). Its `index.theme` has `Inherits=Yaru,Humanity,hicolor` (VERIFIED).
- No homedrive process, unit or directory (`~/gdrive`, `~/GoogleDrive`, `~/HomeDrive`) was touched. `pgrep -a nautilus` returned nothing at check time.

---

# Part A: nautilus-python on Nautilus 50

## A1. Package, extension directories, reload

**Package.** `apt-cache show python3-nautilus` (VERIFIED): `Version: 4.1.0-1build1`; `Depends: gir1.2-nautilus-4.1, python3-gi (>= 3.0), libc6, libglib2.0-0t64, libnautilus-extension4 (>= 43~beta), libpython3.14 (>= 3.14.1)`. The Ubuntu pool also lists source `nautilus-python_4.1.0-2`. apt on this host does not offer it, and I did not check for a 4.1.0-2 binary (UNKNOWN). NP-SRC `NEWS.md` (4.1.0 entry) says: "Removed `MenuItem.icon`, `MenuItem.priority`, `MenuItem.tip` from docs. These were unsupported for a long time and now Nautilus officially deprecated them." (VERIFIED)

**API version.** NP-SRC `meson.build` defines `NAUTILUS_4_1_API`. `src/nautilus-python.c` lines 188-190 call `gi.require_version('Nautilus', '4.1')` under that define (VERIFIED). Nautilus' extension API is `nautilus_extension_version = '4.1'` (NAU-SRC `meson.build:15`), so the GIR is `Nautilus-4.1` (NAU-GIR).

**Extension directories.** NP-SRC `README.md`, section "Running Extensions", lists in order: `$XDG_DATA_HOME/nautilus-python/extensions` (for example `~/.local/share/...`); `nautilus_prefix/share/nautilus-python/extensions`; `$XDG_DATA_DIRS/nautilus-python/extensions` (for example `/usr/share/...`). `nautilus_python_check_all_directories` (`src/nautilus-python.c` lines 223-258) builds the same list. The package's `nautilus-python.pc` sets `prefix=/usr` and `pythondir=${datadir}/nautilus-python/extensions` with `datadir=${prefix}/share` (NP-DEB `usr/share/pkgconfig/nautilus-python.pc`). So the system directory is `/usr/share/nautilus-python/extensions`. (VERIFIED.) Files ending in `.py` in these directories are loaded at startup (`nautilus_python_load_dir`, `src/nautilus-python.c` lines 107-140) (VERIFIED).

**Reload.** NP-SRC `README.md`, section "Issues": "It is currently not possible to reload a Python script without restarting Nautilus." (VERIFIED.) `-q, --quit` ("Quit Nautilus.") is in the option table of `src/nautilus-application.c` near line 770 (NAU-SRC, VERIFIED). Relaunching afterwards is INFERRED from normal startup. I did not test a quit/relaunch cycle.

**Load model.** `nautilus_module_initialize` (NP-SRC `src/nautilus-python.c` line 260) runs inside the Nautilus process. `libnautilus-python.so` sits in `extensions-4` (NP-DEB file list). So Python code shares Nautilus' process and GLib main loop (VERIFIED from module structure; consequences in A6).

## A2. InfoProvider

**What nautilus-python calls.** NP-SRC `src/nautilus-python-object.c`:

- `update_file_info` wrapper, lines 309-345. If the Python object defines `update_file_info_full`, it is called as `(provider, handle, closure, file)`; otherwise `update_file_info(file)`. The return value must be `None` (COMPLETE) or an int (`OperationResult`). (VERIFIED)
- `cancel_update` wrapper, lines 286-307, calls `cancel_update(provider, handle)`. (VERIFIED)

`update_file_info_full` is a nautilus-python name. Nautilus has no such vfunc.

**Nautilus 50 C interface.** NAU-SRC `libnautilus-extension/nautilus-info-provider.h` declares `update_file_info(provider, file, GClosure *update_complete, NautilusOperationHandle **handle)`, `cancel_update(provider, handle)`, and `nautilus_info_provider_update_complete_invoke(GClosure *update_complete, NautilusInfoProvider *provider, NautilusOperationHandle *handle, NautilusOperationResult result)`. NAU-GIR contains no `update_file_info_full` (VERIFIED: grep for `_full` in the GIR finds no `update_file_info` variant).

**Enum.** NAU-GIR `Nautilus-4.1.gir` (about line 2362) defines `OperationResult` with members `complete`, `failed`, `in_progress`. The Python spelling `Nautilus.OperationResult.IN_PROGRESS` is INFERRED from GI naming and the upper-case usage in NP-SRC docs.

**`update_complete_invoke` argument order: sources disagree.**

- NP-SRC `docs/reference/nautilus-python-info-provider.xml` lists `provider, handle, closure, result`. (VERIFIED)
- NP-SRC `examples/update-file-info-async.py` calls `Nautilus.info_provider_update_complete_invoke(closure, provider, handle, Nautilus.OperationResult.FAILED)`. (VERIFIED)
- NAU-GIR gives `update_complete (GClosure), provider, handle, result` for `InfoProvider.update_complete_invoke` (about lines 1558-1594). The top-level `info_provider_update_complete_invoke` (about lines 2912-2935) is marked `moved-to="InfoProvider.update_complete_invoke"`. (VERIFIED)

The example and the GIR agree, and the reference doc does not. I used the GIR order. Whether the method form `Nautilus.InfoProvider.update_complete_invoke` works from Python is UNKNOWN (not run).

**`cancel_update`.** In the GIR as a virtual and a method (about lines 1595 and 1665) (VERIFIED). Nautilus calls it when a request is no longer needed: `extension_info_cancel()` in `src/nautilus-directory-async.c` (line 3851) (VERIFIED).

**When it is called.** NAU-SRC `src/nautilus-directory-async.c` and `src/nautilus-file.c`:

- A `NautilusFile` keeps `pending_info_providers`. `lacks_extension_info()` (directory-async.c line 1684) is true while that list is non-empty (VERIFIED).
- `extension_info_start()` (directory-async.c line 3975) calls `nautilus_info_provider_update_file_info` for the first pending provider (call at about line 4009). COMPLETE or FAILED finishes it at once. IN_PROGRESS stores the handle and waits (VERIFIED).
- The list is re-armed by `nautilus_file_invalidate_extension_info_internal()` (file.c line 7901), which is called from:
  - `nautilus_file_init()` (file.c about line 200), so each new `NautilusFile` (VERIFIED);
  - `nautilus_directory_notify_files_changed()` (`src/nautilus-directory.c` line 1088, loop about lines 1100-1110), so each monitored change (VERIFIED);
  - `nautilus_file_invalidate_attributes()` when the `EXTENSION_INFO` bit is set (file.c line 8017). The files view requests that bit (`src/nautilus-files-view.c` about lines 4690 and 8579) (VERIFIED);
  - the extension's own `invalidate_extension_info()` (file.c line 9102) (VERIFIED).

So the provider runs once per file at creation, after each monitored change, and whenever the extension asks. Whether re-opening a directory re-requests every file is UNKNOWN; I did not trace `NautilusFile` lifetime across views.

**Serialization.** `extension_info_start()` returns early when `extension_info_in_progress != NULL` (directory-async.c line 3984) (VERIFIED). One IN_PROGRESS request per directory at a time. A request that never completes therefore blocks extension info for that directory. Whether there is a timeout is UNKNOWN; I did not find one.

**Completion.** `info_provider_callback` (directory-async.c line 3955) stores the response and schedules `info_provider_idle_callback` with `g_idle_add_full` (about lines 3965-3972). Completion is handled on the main loop (VERIFIED).

## A3. Emblems

**API.** `add_emblem(name)` is `nautilus_file_info_add_emblem` (NAU-SRC `libnautilus-extension/nautilus-file-info.c` lines 430-442). `add_emblem` in `src/nautilus-file.c` (lines 9037-9055) puts the name into `pending_extension_emblems` during a provider call, otherwise into `extension_emblems`, then calls `nautilus_file_changed()` (VERIFIED).

**Icon names.** `nautilus_file_get_emblem_icons()` (`src/nautilus-file.c` lines 4687-4720) builds one `GThemedIcon` per keyword with names `"emblem-" + keyword` and then `keyword`. So `add_emblem("synchronizing")` tries `emblem-synchronizing`, then `synchronizing`. A name already starting with `emblem-` is tried as `emblem-emblem-...` first (VERIFIED).

**Rendering.** Emblems are drawn in the list-view name cell (`src/nautilus-name-cell.c` about lines 200-230; the list view creates this cell at `src/nautilus-list-view.c` line 846) and in the grid cell (`src/nautilus-grid-cell.c` about lines 145-170) (VERIFIED). Both call `gtk_icon_theme_has_gicon()` and skip any emblem the theme lacks, with a `g_warning` ("Failed to add emblem. ... not found in the icon theme"). Nothing is drawn for a missing icon (VERIFIED). The visual result is INFERRED; I did not run Nautilus.

**History (NAU-SRC `NEWS`).** "Fix read-only/not accessible emblems" (line 40, section 50.1). "Update emblems with symbolics" (line 511, section 47.beta). "Show custom emblems from extensions again" (line 783, section 44.1). "Reintroduce emblems independently of file icon" (line 977, section 44.1). The wording suggests extension emblems were lost in the GTK 4 port and restored in 44.1. I found no later removal. I did not search the Nautilus bug tracker, so "no known regression" is UNKNOWN.

**Icon names on this host.** The active theme `Yaru-prussiangreen` inherits Yaru. `find /usr/share/icons/Yaru-prussiangreen /usr/share/icons/Yaru -iname 'emblem-*'` lists (VERIFIED) among others: `emblem-default`, `emblem-important`, `emblem-synchronizing`, `emblem-readonly`, `emblem-shared`, `emblem-unreadable`, `emblem-urgent`, `emblem-system`, `emblem-symbolic-link`, `emblem-insync-*`, `emblem-dropbox-*`, and `-symbolic` variants. Adwaita on this host has only `emblem-important-symbolic.svg`, `emblem-readonly.png`, `emblem-shared.png`, `emblem-symbolic-link.png`, `emblem-synchronizing.png`, `emblem-system-symbolic.svg`, `emblem-unreadable.png` (VERIFIED). Whether a symbolic-only name resolves when requested without `-symbolic` is UNKNOWN (not tested).

**Custom icons.** GTK must find the icon in the theme it uses. The freedesktop spec says: "Implementations are required to look in the "hicolor" theme if an icon was not found in the current theme." (FDO-ICON, VERIFIED.) The same page lists the default search as "$HOME/.icons (for backwards compatibility)", then "$XDG_DATA_DIRS/icons and in /usr/share/pixmaps (in that order)" (VERIFIED). It does not mention `$XDG_DATA_HOME/icons` (`~/.local/share/icons`). So whether GTK 4 searches `~/.local/share/icons` is UNKNOWN from these sources. A package would normally install into `/usr/share/icons/hicolor/` (INFERRED).

## A4. ColumnProvider

- Still in Nautilus 50: `nautilus-column-provider.h` (NAU-SRC) and the GIR `ColumnProvider.get_columns` (NAU-GIR, about lines 164-250) (VERIFIED).
- `get_extension_columns()` (`src/nautilus-column-utilities.c` lines 169-190) feeds `nautilus_get_common_columns()` (lines 241-250). `nautilus_get_columns_for_file()` (lines 268-276) returns that list. The column chooser builds its rows from it (`src/nautilus-column-chooser.c` about line 506), so extension columns appear under Visible Columns (VERIFIED). The list view uses the same list (`src/nautilus-list-view.c` line 153) (VERIFIED).
- The docs say a column is "displayed when the user is in List mode" (NP-SRC `docs/reference/nautilus-python-column-provider.xml`) (VERIFIED).
- `add_string_attribute(attribute_name, value)` is `nautilus_file_info_add_string_attribute` (NAU-SRC `nautilus-file-info.c`, about line 471; GIR `FileInfo`). How the list cell draws that text is INFERRED; not run.

## A5. MenuProvider

**Signatures.** NAU-SRC `libnautilus-extension/nautilus-menu-provider.h`: `GList *get_file_items(NautilusMenuProvider *provider, GList *files)` and `GList *get_background_items(NautilusMenuProvider *provider, NautilusFileInfo *current_folder)`. There is no window argument (VERIFIED). nautilus-python (`src/nautilus-python-object.c` lines 164-250) calls the `_full` variant with the provider first when defined, otherwise `get_file_items(files)` / `get_background_items(folder)` (VERIFIED). The migration doc (`docs/reference/nautilus-python-migrating-to-4.xml`) says the window argument was removed in the Nautilus 4.0 API (VERIFIED).

**Submenus.** `Nautilus.Menu`, `set_submenu()`, `append_item()` exist (NP-SRC `docs/reference/nautilus-python-menu.xml`). Nautilus builds nested GMenus recursively in `build_menu_for_extension_menu_items()` (`src/nautilus-files-view.c` line 4883; `g_menu_item_set_submenu` about line 4924) (VERIFIED).

**`sensitive`.** Writable property, default TRUE (NAU-GIR, `MenuItem` about line 2080). `add_extension_action()` (`src/nautilus-files-view.c` line 4858) copies it into a `GSimpleAction` via `g_simple_action_set_enabled()` (VERIFIED). The greyed-out appearance is INFERRED.

**`tip`: not shown.**

- NAU-GIR: `tip` is `deprecated="1" deprecated-version="4.1"`, doc "This property has no effect." `icon` and `priority` are deprecated the same way (VERIFIED).
- NAU-SRC `libnautilus-extension/nautilus-menu-item.c` (about lines 343-350) has the same doc comment (VERIFIED).
- The files view reads only `label`, `menu`, `name` and `sensitive` when building items (`src/nautilus-files-view.c` about lines 4866-4906). Nothing reads `tip`, `icon` or `priority` there (VERIFIED).

So no tooltip is shown. I found no documented way to explain why an item is disabled (UNKNOWN). The only text a menu item shows is its `label`. A label such as "Pin (offline)" is one option. Whether a disabled item can open a dialog is not established.

**When menus are built.** `nautilus_files_view_update_context_menus()` (`src/nautilus-files-view.c` line 8102) calls `update_extensions_menus()` (line 4944) in browse mode (line ~8124). It is called from `update_context_menus_if_pending()` (line 4366) and other paths, and many events schedule it (for example lines ~638, 2889, 2936, 2950, 3055, 3059, 3600, 3763, 4013) (VERIFIED call sites). So `get_file_items()` runs on those events, not only on right-click. How often that is in practice is INFERRED.

## A6. Threading

- Nautilus calls providers from its directory machinery on the main loop. `update_file_info` is reached from `extension_info_start()` (directory-async.c line 3975), which `start_or_stop_io()` (line 4032) calls. Threads are created in `nautilus-directory-async.c` only for thumbnails (line ~3335, `g_task_run_in_thread`), and in `nautilus-file.c` only for rename chains (line ~2122, `g_thread_pool_new`). The extension-info path creates no thread (VERIFIED). That the main loop drives it is INFERRED from this plus GTK-THR.
- GTK 4 docs: "Most GTK objects are not threadsafe and can only be used from the main thread." and "GTK requires that the default GLib main context is iterated, in order for idles and timeouts to work." (GTK-THR, VERIFIED.)
- The extension runs in-process (A1), so a blocking call in any provider blocks the whole Nautilus UI (INFERRED from A1 and GTK-THR).
- Nextcloud's `ask_for_menu_items()` (NC lines 229-277) sets `timeout = 0.1` (line 236) and loops on a socket read for up to 100 ms, on the menu path. That is a blocking example to avoid (VERIFIED from source).
- Calling `invalidate_extension_info()` or `add_emblem()` from a worker thread is not documented either way. GTK-THR implies it is unsafe. Marshalling onto the main context with `GLib.idle_add` is the usual pattern; the GLib docs for `g_idle_add` were not fetched (UNKNOWN).
- nautilus-python takes the GIL for each callback (`pyg_gil_state_ensure` in `nautilus-python-object.c`) (VERIFIED).

## A7. File path from a NautilusFileInfo

- `get_location()` returns a `GFile` built from the directory's location (NAU-SRC `src/nautilus-file.c` lines 9162-9170). I read it as in-memory, but did not trace every branch (INFERRED no I/O).
- `get_uri()` (`nautilus_file_get_uri`, file.c line 8887) builds from the location. `get_uri_scheme()` (file.c line 8935) returns the scheme of the directory's location (VERIFIED).
- Nautilus' own doc: "Non-native files may have local paths in FUSE mounts. The only way to know if that's the case is to test if GIO reports a path." (`nautilus_directory_is_local_or_fuse`, `src/nautilus-directory.c` lines 672-694) (VERIFIED). `nautilus_file_has_local_path()` (file.c line 2371) wraps it (VERIFIED).
- A homedrive mount at `~/HomeDrive` is an ordinary local path under `$HOME`, so it should give a native `file://` GFile and `get_location().get_path()` should return it (INFERRED). Not run, so UNKNOWN in practice.
- Check `get_uri_scheme() == "file"` before using a path, as NC's `update_file_info` does (`syncstate.py`, from line 440).
- Python's `GFile.get_path()` is a standard GIO call (INFERRED; not fetched).

## A8. Notifications and dialogs

- Nautilus sends its own notifications through its `GApplication`: `nautilus_application_send_notification()` calls `g_application_send_notification()` (`src/nautilus-application.c` lines 837-842) (VERIFIED).
- GIO-NOTIF: "It is an error to call this function if `application` has no application ID." (VERIFIED.) The page does not say whether the application must be registered (UNKNOWN from that page).
- Whether `Gio.Application.get_default()` inside an extension returns Nautilus' registered application, and its app ID, is UNKNOWN. I did not find the app ID string in `nautilus-application.c`.
- `notify-send` is installed (`/usr/bin/notify-send`). Calling it as a subprocess needs no GTK and no app ID. Not tested from Nautilus (UNKNOWN in practice).
- NP-SRC `migrating-to-4.xml` says "it is not possible to use multiple versions of GTK in the same process", so an extension opening windows must use GTK 4. Whether Nautilus supports extension-owned windows (parenting, modality) is UNKNOWN.
- Nextcloud shows no dialogs itself; it hands actions to the desktop client over its socket (NC `context_menu_action`, line 339). Dropbox, Seafile and other extensions were not checked. The `libnautilus-dropbox.so` on this host is a native extension, which I did not read.

## A9. Reference design: Nextcloud `syncstate.py`

Source: NC (fetched 2026-12-02, master, not pinned).

**Transport.** A Unix stream socket at `$XDG_RUNTIME_DIR/Nextcloud/socket` (`get_runtime_dir()`, line 35; `_connectToSocketServer()`, lines 84-93). Messages are newline-terminated `CMD:args` text. A failed connect retries every 5 s (`GObject.timeout_add(5000, ...)`, lines 62, 68). The socket is watched with `GObject.io_add_watch(..., self._handle_notify)` (line 91), so reads run on the GLib main loop (VERIFIED).

**Extension to client** (VERIFIED): `VERSION:` and `GET_STRINGS:` on connect (lines 93-94); `RETRIEVE_FILE_STATUS:<path>` and `RETRIEVE_FOLDER_STATUS:<path>` (lines 360-363); `GET_MENU_ITEMS:<paths joined by \x1e>` (line 232), then reads `MENU_ITEM:` lines until `GET_MENU_ITEMS:END`; and one action command per menu item such as `SHARE:<path>` (line 341).

**Client to extension** (VERIFIED from `handle_commands` lines 379-419 and `handle_server_response`): `STATUS:<state>:<path>` (line 382); `UPDATE_VIEW:` (line 411); `REGISTER_PATH:` and `UNREGISTER_PATH:` (lines 416-418); `VERSION:`, `STRING:`, `MENU_ITEM:<action>:<flags>:<label>`. The states are `OK`, `SYNC`, `NEW`, `IGNORE`, `ERROR`, `NOP`, with `+SWM` for shared. `set_emblem` (lines 421-439) maps each to one or two emblem names such as `Nextcloud_ok`. The client must ship those icons (INFERRED; not checked).

**Non-blocking `update_file_info`.** It returns without waiting (lines 440-473). It records the item with state `None`, sends `RETRIEVE_FILE_STATUS`, and returns. It returns no IN_PROGRESS. The answer arrives later as a `STATUS` push, which calls `add_emblem` on the stored item (VERIFIED).

**Refresh.** On a state change the code calls `item.invalidate_extension_info()` (line 403) and sets `skipNextUpdate`, so the next `update_file_info` does not ask again. `UPDATE_VIEW` and register/unregister call `invalidate_items_underneath` (line 365), which invalidates each stored item under a path (VERIFIED).

**Caveat.** The menu path blocks for up to 100 ms (A6). NC also keeps its own table of `NautilusFile` objects (`nautilusVFSFile_table`) that it must keep consistent with Nautilus.

---

# Part B: rclone v1.76.0 `vfs`

## B0. Reachability from `*vfs.VFS`

- `*vfs.VFS` has an unexported field `cache *vfscache.Cache` (RCLONE `vfs/vfs.go` line 185). No exported method returns it (VERIFIED: I listed the exported methods of `VFS` in `vfs/vfs.go`). Every cache-level call below is therefore unreachable from a `*vfs.VFS` alone. `SetCacheMode()` creates the cache with `vfscache.New()` (`vfs/vfs.go` lines 373-390) (VERIFIED).
- homedrive already holds the VFS. `mountlib.MountPoint` has exported `VFS *vfs.VFS` (RCLONE `cmd/mountlib/mount.go` lines 212-219). homedrive uses it as `m.mp.VFS.Busy()` (`homedrive/internal/desktop/mounter_rclone.go` lines 104-106) (VERIFIED).
- `rc` commands are registered in `init()` of `vfs` (RCLONE `vfs/rc.go`). They can be called without HTTP: `rc.Calls.Get(path)` returns `*rc.Call`, and `Call.Fn` is exported (RCLONE `fs/rc/registry.go` lines 18-19, 51-53, 73) (VERIFIED from source; not executed). The `fs` parameter may be omitted when only one VFS is active (`getVFS`, `vfs/rc.go` lines 29-54) (VERIFIED).
- `AGENTS.md` allows `fs/rc` "if needed" only in `homedrive/internal/desktop` and `homedrive/cmd/homedrive/mount*.go` (VERIFIED from the project file).

## B1. Per-file dirty, waiting to upload, uploading

- **`VFS.Stats()`** (`vfs/vfs.go` lines 322-347) returns `fs`, `opt`, `inUse`, `metadataCache` (`dirs`, `files`) and, with the cache on, `diskCache` from `Cache.Stats()` (`vfs/vfscache/cache.go` lines 154-175): `path`, `pathMeta`, `hashType`, `uploadsInProgress`, `uploadsQueued`, `files`, `erroredFiles`, `bytesUsed`, `outOfSpace`. These are aggregates with no per-path detail (VERIFIED).
- **`vfs/queue`** (`vfs/rc.go` lines 467-512). The help text lists, per item: `name` (full path), `id`, `size`, `expiry` (seconds until eligible, "may go negative"), `tries`, `delay` (seconds), `uploading`. The Go type is `writeback.QueueInfo` (`vfs/vfscache/writeback/writeback.go` lines 477-485). `Cache.Queue()` returns `rc.Params{"queue": []QueueInfo}` (`cache.go` lines 176-181). The rc function returns `nil, nil` when the cache is off (rc.go lines 503-512). Sorting: uploading first, then by expiry (writeback.go about lines 488-525) (VERIFIED).
- **Only queued items appear.** A file open for write is not queued until closed. `item.Close` calls `writeback.Add` only when `info.Dirty` (`vfs/vfscache/item.go` about lines 826-845) (VERIFIED).
- **`VFS.Busy()`** (`vfs/vfs.go` lines 474-478) is true when any writer or cached item is in use. Aggregate only (VERIFIED).
- **`File` and `Node`.** Neither has an exported dirty method: the `Node` interface is `vfs/vfs.go` lines 58-74 and `File` has no `IsDirty` (`vfs/file.go`). The dirty flag is `Item.IsDirty()` (`item.go` lines 460-465) and `Cache.DirtyItem()`, both unreachable (B0) (VERIFIED).
- The dirty flag is also written to disk as JSON `Info.Dirty` (`item.go` lines 76-84; encoder lines 202-220). Reading those files uses an internal format; its stability is UNKNOWN.

## B2. Per-file cached, partially cached, not cached

- `Cache.Item(name)` (`cache.go` lines 367-370) returns `*Item`. `Cache.Exists(name)` (lines 372-380) "will validate the backing file and metadata", so it can do I/O (VERIFIED).
- `Item.HasRange(r)` (`item.go` lines 1223-1227) and `Item.FindMissing(r)` (lines 1229-1240) answer range questions against `Info.Rs`, the present byte ranges (`item.go` lines 76-84). `Item.GetSize()` is at line 408. No exported call returns the total cached byte count (VERIFIED).
- All of these need a `*Cache` (B0). There is no exported route from `*vfs.VFS` to per-item cached state.
- `VFS.Stats()` exposes `diskCache.path` and `diskCache.pathMeta` (the on-disk data and metadata roots). Reading those files directly bypasses the API. That would be unsupported (INFERRED).

## B3. Evicting one item ("Free up space")

- **`vfs/forget`** (`vfs/rc.go` lines 171-229) forgets directory listings only. `file*` keys call `root.ForgetPath(path, fs.EntryObject)`, `dir*` keys call `ForgetPath(..., fs.EntryDirectory)`, and no keys call `root.ForgetAll()`. The cache is not touched (VERIFIED).
- **`Cache.Remove(name)`** (`cache.go` lines 487-500) is unreachable (B0). It deletes the item from the map and calls `item.remove("file deleted")`. That path does not check open handles or the dirty flag. `_remove` cancels any queued upload first (`item.go` lines 988-996; `writeback.go` `_remove` lines 285-300). **On a dirty item, it cancels a pending upload** (VERIFIED).
- **`Item.RemoveNotInUse(maxAge, emptyOnly)`** (`item.go` lines 1011-1047) refuses when `opens != 0`, `Info.Dirty`, or a grace timer runs. It is the safe primitive, but unreachable (B0) (VERIFIED).
- **`Item.Reset()`** (`item.go` from line 1049) returns `SkippedDirty` for dirty items and `SkippedGrace` during the grace period. Unreachable (B0) (VERIFIED).
- **Open file.** `_remove` calls `os.Remove` on the cache file (`item.go` lines 955-965) whether or not it is open. On Linux the open descriptor would keep reading the unlinked data (INFERRED from POSIX; not run).
- **Do not use `VFS.Remove` or `File.Remove` for eviction.** `File.Remove` calls `cache.Remove`, then `f.o.Remove(f.ctx)`, which deletes the object on Drive (RCLONE `vfs/file.go` lines 663-703) (VERIFIED).
- The cache cleaner also evicts by age and size. Defaults: `vfs_cache_max_age` 3600 s, `vfs_cache_max_size` -1 (off), `vfs_cache_poll_interval` 60 s (`vfs/vfscommon/options.go`). homedrive sets `CacheMaxSize`, `CacheMaxAge` and `CachePollInterval` (`mounter_rclone.go` lines 83-92) (VERIFIED).

## B4. "Download now": filling the cache

- In `CacheModeFull` (set by homedrive at `mounter_rclone.go` line 85), a read-only open takes the `openRW` path (`vfs/file.go` lines 900-902), so reads go through the cache (VERIFIED).
- Reads fill byte ranges on demand: `ReadAt` calls `_ensure`, which uses the downloaders (`vfs/vfscache/item.go` about lines 1280-1410) (VERIFIED). Reading the whole file fills the whole cache file. A partial read fills only what was read.
- I found no whole-file prefetch API in `vfs` (UNKNOWN whether one exists elsewhere; only `vfs` was searched).
- `VFS.ReadFile(name)` (`vfs/vfs.go` lines 906-913) calls `vfs.Open` and `io.ReadAll`, which holds the whole file in memory. Reading in chunks through the handle is the safer form on a Pi 3B+ (INFERRED from the code and the `AGENTS.md` memory rule).

## B5. Refreshing a directory listing

- **`vfs/refresh`** (`vfs/rc.go` lines 56-170): with no keys it re-reads the root (or the whole tree with `recursive`); `dir*` keys re-read that directory through unexported `Dir.readDir()` (VERIFIED).
- Exported equivalents:
  - `VFS.Root()` (`vfs/vfs.go` line 510) returns the root `*Dir`.
  - `Dir.ReadDirAll()` (`vfs/dir.go` lines 1000-1018) calls `_readDir()`, which lists only when stale (`_age`, `dir.go` lines 351-358, against `DirCacheTime`, default 5 min; `_readDir` lines 527-537).
  - `Dir.ForgetAll()` (`dir.go` lines 215-250) clears entries unless virtual entries exist.
  - `Dir.ForgetPath(relativePath, entryType)` (`dir.go` lines 298-309) marks the parent stale and, for directories, forgets the subtree.
  - `VFS.FlushDirCache()` (`vfs/vfs.go` lines 456-459) is `root.ForgetAll()` (VERIFIED).
- `VFS.ForgetPath` does **not** exist; a grep for `func (vfs *VFS) Forget` in `vfs/` found nothing (VERIFIED).
- Forcing a re-list of one directory: forget it through its parent `Dir`, then `ReadDirAll()` on it (INFERRED from the calls above; not run).

## B6. Drive file ID for a path

- `File.DirEntry()` (`vfs/file.go` lines 710-714) returns the stored `fs.DirEntry` (`f.o`) under a read lock, with no I/O (VERIFIED).
- The ID interface is `fs.IDer`, method `ID() string` (RCLONE `fs/types.go` lines 166-170). The Drive object gets it from `baseObject.ID()` (RCLONE `backend/drive/drive.go` lines 4649-4652), and `Object` embeds `baseObject` (`drive.go` lines 904-905). So `entry.(fs.IDer)` yields the Drive file ID (VERIFIED).
- `f.o` is nil for files that have no backing object yet. `newFile(d, path, nil, leaf)` is called with nil at `vfs/dir.go` lines ~487 and ~1078 (VERIFIED). That nil means "no ID yet" is INFERRED.
- Walking to a path is not free. `VFS.Stat` (`vfs/vfs.go` lines 526-552) calls `Dir.stat` per level, which calls `_readDir` (`vfs/dir.go` lines 868-876), which re-lists when stale. So "no network call" holds only when parent listings are fresh (VERIFIED).

## B7. Upload failure visibility

- **Retry** (`vfs/vfscache/writeback/writeback.go` `upload`, lines 346-391). The first delay is `vfs_write_back` (default 5 s; `_newItem`, lines 140-155). On error the delay doubles, capped at `maxUploadDelay = 5 * time.Minute` (line 19), and the item is re-queued. There is **no maximum number of tries**; the code has a FIXME: "should this have a max number of transfer attempts?" (line ~358). A cancelled upload logs at info and resets the delay (VERIFIED).
- **Logging.** A failed try logs with `fs.Errorf`: "vfs cache: failed to upload try #%d, will retry in %v: %v". Success logs with `fs.Infof` (writeback.go about lines 363-383) (VERIFIED). Where rclone's logs go inside homedrive is UNKNOWN; I did not read homedrive's rclone logging setup.
- **Per item.** `tries`, `delay` and `uploading` are in `vfs/queue`. The error text is **not** stored per item (VERIFIED).
- `Cache.errItems` (`cache.go` lines 59, 128, 675) records reset errors from the cache cleaner (ENOSPC), not upload errors. Stats shows only its count as `erroredFiles` (`cache.go` line 169) (VERIFIED).

## B8. Change notification

- `vfs.New` passes `vfs.root.changeNotify` to the backend's `ChangeNotify` feature (`vfs/vfs.go` lines 252-258). `Dir.changeNotify` invalidates cached listings only (`vfs/dir.go` lines 281-290) (VERIFIED).
- No exported callback or event exists on `*vfs.VFS`, so the app cannot learn which paths changed from the VFS (VERIFIED from the exported method list).
- The Drive backend's `ChangeNotify` polls the Changes API when a poll interval is set (RCLONE `backend/drive/drive.go` lines 3241-3300). The VFS default `poll_interval` is 1 min (`vfs/vfscommon/options.go`) (VERIFIED).
- `AGENTS.md` says homedrive polls Drive Changes itself every 30 s. I did not read that code, so the relationship between the two pollers is UNKNOWN.

---

# What I could not establish

1. Nothing was run inside Nautilus. No extension was loaded, no emblem or menu was seen, and python3-nautilus was not installed. Every "renders", "greys out" or "is called" statement rests on source reading.
2. The Python method form `Nautilus.InfoProvider.update_complete_invoke` was not tested.
3. Whether IN_PROGRESS requests time out. I found no timeout in the code read.
4. Whether extension info is re-requested on F5 or back-navigation.
5. Whether GTK 4 on Ubuntu searches `~/.local/share/icons`. The fetched freedesktop text lists `$HOME/.icons`, `$XDG_DATA_DIRS/icons` and `/usr/share/pixmaps`, not `$XDG_DATA_HOME/icons`.
6. Whether a symbolic-only emblem name resolves when requested without `-symbolic`.
7. An accepted pattern for explaining a disabled menu item. Nautilus does not show `tip`.
8. Nautilus' application ID, and whether `Gio.Application.get_default()` works inside an extension.
9. Whether `GLib.idle_add` may be called from a worker thread (GLib docs not fetched).
10. Whether a homedrive FUSE path at `~/HomeDrive` yields a native `file://` GFile in Nautilus.
11. Dropbox, Seafile and other extensions' designs (only Nextcloud was read).
12. Where rclone's logs go inside homedrive.
13. Whether `vfs` offers any per-file pin. None was found.
14. Whether `Dir.ForgetAll()` drops `*File` objects that have open handles. I read that it clears `d.items` when there are no virtual entries (`dir.go` about lines 237-250) and did not trace the effects.
15. Whether a whole-file prefetch exists anywhere in rclone (only `vfs` was searched).
16. Whether the Ubuntu nautilus-python binary matches the 4.1.0 source tarball exactly. I read the tarball, not a built `.so`.
17. Current Nautilus issue-tracker status for emblems or extension API regressions. Not searched.
18. Whether python3-nautilus 4.1.0-2 is available as a binary on Ubuntu 26.04.

# Implications for the design

Available now, without homedrive bookkeeping:

- **Per-item emblems** via `add_emblem()`, shown in list and grid views (A3). Use names from the active theme, or ship icons in a hicolor theme directory (lookup caveat in A3).
- **Context menu** items with `sensitive=False` for disabled commands, and submenus (A5). The reason has to go in the label, because `tip` is ignored.
- **List-view column** via `ColumnProvider` and `add_string_attribute` (A4).
- **Upload queue listing**: `vfs/queue` through `rc.Calls.Get("vfs/queue")` gives name, id, size, expiry, tries, delay and uploading for each queued item (B1). It needs `fs/rc`, which is allowed in the desktop packages.
- **Aggregate busy state**: `VFS.Busy()` (B1).
- **Drive file ID**: `File.DirEntry()` plus `fs.IDer` (B6), with no network call when the parent listing is fresh.
- **Directory refresh**: `Dir.ForgetPath` on the parent, then `Dir.ReadDirAll()` (B5).
- **Filling the cache for "Download now"**: read through the handle in chunks, not `VFS.ReadFile` (B4). CacheModeFull is already set.
- **Non-blocking provider**: return quickly from `update_file_info` and set the emblem later through `invalidate_extension_info()` on the main loop, as NC does (A9).

Needs homedrive-side bookkeeping, or is not in rclone's public API:

- **Cached, partial or not-cached state per item**: not exposed from `*vfs.VFS` (B2). homedrive needs its own record.
- **Pinned items**: no pin concept in `vfs` (item 13). Pins, and the rule that the cleaner must not evict them, are homedrive's responsibility.
- **"Free up space" for one item**: no exported single-item eviction (B3). `vfs/forget` does not touch the cache. `Cache.Remove` cancels uploads and is unreachable. `File.Remove` deletes on Drive. Eviction needs a homedrive-side mechanism or an upstream change.
- **Upload error text per item**: not stored (B7). homedrive must capture errors itself, for example from rclone's logs (destination UNKNOWN).
- **Which paths changed**: the VFS does not report them (B8). homedrive's own Drive Changes polling is the source for sync-issue and pending-download states.
- **Conflict copies, sync-issue and pending-download states**: none is an rclone concept. They come from homedrive's own journal (`homedrive/PLAN.md`, `AGENTS.md`). The VFS has no per-file download queue (B4).

Observations, not decisions:

- Menu callbacks and `update_file_info` run on the main loop, so any blocking socket call in them freezes the file manager (A6). NC's 100 ms read is the pattern to avoid.
- `update_file_info` can run many times for one file (A2), so the emblem lookup must be cheap.
- Emblems whose icon is missing are dropped silently (A3). An unthemed name looks like "no state", so the icon install needs checking.
