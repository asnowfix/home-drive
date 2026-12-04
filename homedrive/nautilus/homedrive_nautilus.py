#!/usr/bin/env python3
"""HomeDrive extension for Nautilus (nautilus-python, Nautilus API 4.1).

Emblems, a status column and a "HomeDrive" menu (pin / unpin) for the desktop
mount. It talks only to the agent's control socket (design 6.6) and never
touches the filesystem under the mount. The providers answer from an
in-memory model and never do I/O; the work happens on three worker threads.

This is the only .py file installed in the extension directory (nautilus-python
imports every .py there). The pure-Python parts live in the `lib` directory
next to this file in a source checkout, or in /usr/share/homedrive/nautilus
when packaged; HOMEDRIVE_NAUTILUS_LIB overrides both.

Environment: HOMEDRIVE_RUNTIME_DIR (runtime dir override),
HOMEDRIVE_NAUTILUS_DEBUG=1 (log paths).
"""
import os
import sys

# Highest priority first; each insert(0) goes in front, so walk in reverse.
for _d in reversed((os.environ.get("HOMEDRIVE_NAUTILUS_LIB"), "/usr/share/homedrive/nautilus",
                    os.path.join(os.path.dirname(os.path.abspath(__file__)), "lib"))):
    if _d and os.path.isdir(_d) and _d not in sys.path:
        sys.path.insert(0, _d)

import hd_base as base  # noqa: E402
import hd_model as mdl  # noqa: E402
from hd_engine import Engine, Poster  # noqa: E402

NO_MENU_DOWN = "HomeDrive: agent not running"
NO_MENU_UNSUPPORTED = "HomeDrive: agent version not supported"
NO_MENU_LOADING = "HomeDrive: loading…"


def _pair(used, total):
    """"120 of 256 GiB": the unit is written once when both share it."""
    a, b = mdl.fmt_bytes(used), mdl.fmt_bytes(total)
    return "%s of %s" % (a.split()[0] if a.split()[1] == b.split()[1] else a, b)


class Logic:
    """Everything the providers do, with no gi types: file objects are duck
    typed, so tests drive it with fakes. Menu methods return plain
    (label, sensitive, callback) entries; build_menu turns them into Nautilus
    objects."""

    def __init__(self, engine):
        self.engine = engine

    def _rel(self, f):
        try:
            return base.scope(f.get_uri_scheme(), f.get_location().get_path(), self.engine.mounts)
        except Exception:
            return None

    # ---- InfoProvider / ColumnProvider: model lookups only
    def update_file_info(self, f):
        rel = self._rel(f)
        if rel is None:
            return
        m, e = self.engine.model, self.engine
        e.invalidate(m.see(rel, f))
        if rel == "":
            for em in m.root_emblems():
                f.add_emblem(em)
            return
        base.dbg("update_file_info %s", rel)
        if m.get(rel) is None:
            e.request(rel)
        emblems, text = m.display(rel)
        for em in emblems:
            f.add_emblem(em)
        if text:
            f.add_string_attribute(base.COLUMN, text)

    # ---- MenuProvider
    def file_entries(self, files):
        paths = []
        for f in files:
            rel = self._rel(f)
            if not rel:
                return []
            paths.append(rel)
        return self._entries(paths, False)

    def background_entries(self, folder):
        rel = self._rel(folder)
        return [] if rel is None else self._entries([rel] if rel else [], True)

    def _entries(self, paths, background):
        m, e = self.engine.model, self.engine
        if m.status == "none":
            return []
        for status, label in (("down", NO_MENU_DOWN), ("unsupported", NO_MENU_UNSUPPORTED),
                              ("connecting", NO_MENU_LOADING)):
            if m.status == status:
                return [(label, False, None)]
        unknown = [p for p in paths if m.get(p) is None]
        if unknown:
            for p in unknown:
                e.request(p)
            return [(NO_MENU_LOADING, False, None)]
        out = self._pin_entries(paths) + self._issue_entries(paths)
        if m.live_refusal():
            out.append(("Last pin refused: " + mdl.label_safe(m.live_refusal(), 120), False, None))
        if background:
            out += self._mount_lines()
        return out

    def _pin_entries(self, paths):
        m, e = self.engine.model, self.engine
        pins = [(p,) + m.pin_of(p) for p in paths]
        out = []
        mount = m.mount if isinstance(m.mount, dict) else {}
        cache = mount.get("cache") or {}
        unpinned = [p for p, pin, _ in pins if pin == 0]
        pinned = [p for p, pin, _ in pins if pin == mdl.PIN_SELF]
        if unpinned:
            used, limit = cache.get("pinned_bytes"), cache.get("pin_limit_bytes")
            if len(unpinned) > base.PIN_MAX_ITEMS:
                out.append(("Keep offline (select at most %d items)" % base.PIN_MAX_ITEMS, False, None))
            elif isinstance(used, int) and isinstance(limit, int) and limit > 0 and used >= limit:
                out.append(("Keep offline (pin space full: %s)" % _pair(used, limit), False, None))
            else:
                out.append(("Keep offline (pin)", True, lambda: e.submit("pin", unpinned)))
        if pinned:
            if len(pinned) > base.PIN_MAX_ITEMS:
                out.append(("Remove offline pin (select at most %d items)" % base.PIN_MAX_ITEMS, False, None))
            else:
                out.append(("Remove offline pin", True, lambda: e.submit("unpin", pinned)))
        for _, pin, root in pins:
            if pin == mdl.PIN_INHERITED:
                out.append(('Pinned via "%s"' % mdl.label_safe(root or "a folder"), False, None))
                break
        return out

    def _issue_entries(self, paths):
        m, e = self.engine.model, self.engine
        for p in paths:
            issue = m.issue_of(p)
            if issue:
                code, tries, msg = issue
                reason = msg or ("upload retrying (try %s)" % tries if code == "upload_retrying" else code.replace("_", " "))
                detail = 'Sync issue on "%s": %s' % (p.rsplit("/", 1)[-1], reason)
                return [("Sync issue: " + mdl.label_safe(str(reason)), False, None),
                        ("Show sync issue details", True, lambda: e.submit("notify", [], detail))]
        return []

    def _mount_lines(self):
        mount = self.engine.model.mount
        if not isinstance(mount, dict):
            return []
        out, cache, quota = [], mount.get("cache") or {}, mount.get("quota") or {}
        if isinstance(cache.get("used_bytes"), int) and isinstance(cache.get("cap_bytes"), int):
            line = "Cache " + _pair(cache["used_bytes"], cache["cap_bytes"])
            if isinstance(cache.get("pinned_bytes"), int):
                line += ", pinned " + mdl.fmt_bytes(cache["pinned_bytes"])
            out.append((line, False, None))
        if isinstance(quota.get("used_bytes"), int) and isinstance(quota.get("total_bytes"), int):
            out.append(("Drive %s used" % _pair(quota["used_bytes"], quota["total_bytes"]), False, None))
        waiting = (mount.get("uploads") or {}).get("queued")
        if isinstance(waiting, int) and waiting > 0:
            out.append(("%d upload%s waiting" % (waiting, "" if waiting == 1 else "s"), False, None))
        return out


def _safely(fn):
    try:
        fn()
    except Exception:
        base.LOG.exception("homedrive-nautilus: menu action failed")


MENU_FILE, MENU_BACKGROUND = "File", "Background"


def build_menu(nautilus, entries, scope):
    """Entries -> [one HomeDrive submenu item]. `nautilus` is the gi module.

    `scope` (MENU_FILE or MENU_BACKGROUND) goes into every item name.
    Nautilus 50 builds both menus for one right-click and turns item names
    into actions, so shared names let the folder's action replace the
    file's: pinning a file pinned the folder around it (#237)."""
    if not entries:
        return []
    top = nautilus.MenuItem(name="HomeDrive::%s::Top" % scope, label="HomeDrive")
    sub = nautilus.Menu()
    top.set_submenu(sub)
    for i, (label, sensitive, callback) in enumerate(entries):
        item = nautilus.MenuItem(name="HomeDrive::%s::Item%d" % (scope, i), label=label, sensitive=sensitive)
        if callback is not None:
            item.connect("activate", lambda _item, cb=callback: _safely(cb))
        sub.append_item(item)
    return [top]


def create_logic(glib, env=None):
    """Wire model, engine and workers. Reads the discovery file once, here
    (a small read in the runtime dir, never in the mount)."""
    env = os.environ if env is None else env
    model = mdl.Model()
    poster = Poster(glib)
    rdir = base.runtime_dir(env)
    engine = Engine(model, lambda: base.load_discovery(rdir), poster.post)
    first = base.load_discovery(rdir)
    engine.mounts = first.mounts if first else ()
    poster.start()
    engine.start()
    return Logic(engine)


try:
    import gi
    gi.require_version("Nautilus", "4.1")
    from gi.repository import GLib, GObject, Nautilus
except (ImportError, ValueError):
    Nautilus = None

if Nautilus is not None:
    class HomeDriveProvider(GObject.GObject, Nautilus.InfoProvider,
                            Nautilus.MenuProvider, Nautilus.ColumnProvider):
        def __init__(self):
            super().__init__()
            self._logic = create_logic(GLib)

        def update_file_info(self, file):
            try:
                self._logic.update_file_info(file)
            except Exception:
                base.LOG.exception("homedrive-nautilus: update_file_info failed")

        def get_file_items(self, files):
            try:
                return build_menu(Nautilus, self._logic.file_entries(files), MENU_FILE)
            except Exception:
                base.LOG.exception("homedrive-nautilus: get_file_items failed")
                return []

        def get_background_items(self, current_folder):
            try:
                return build_menu(Nautilus, self._logic.background_entries(current_folder), MENU_BACKGROUND)
            except Exception:
                base.LOG.exception("homedrive-nautilus: get_background_items failed")
                return []

        def get_columns(self):
            return (Nautilus.Column(name="HomeDrive::Status", attribute=base.COLUMN,
                                    label="HomeDrive", description="HomeDrive sync state"),)
