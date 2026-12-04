#!/usr/bin/env python3
"""The model and the presentation tables of the HomeDrive Nautilus extension
(design 6.3, 6.4). Main loop only: no I/O, no threads, no gi."""
import collections
import posixpath
import time

import hd_base as base

# flags: pin bits 0-1, cache bits 2-3, transfer bits 4-5, retrying bit 6.
PIN_SELF, PIN_INHERITED = 1, 2
CACHE_NONE, CACHE_PARTIAL, CACHE_FULL = 1, 2, 3
TR_UPLOADING, TR_UPLOAD_QUEUED, TR_DOWNLOAD_QUEUED = 1, 2, 3
_PIN = {"self": PIN_SELF, "inherited": PIN_INHERITED}
_CACHE = {"none": CACHE_NONE, "partial": CACHE_PARTIAL, "full": CACHE_FULL}
_TRANSFER = {"uploading": TR_UPLOADING, "upload_queued": TR_UPLOAD_QUEUED,
             "download_queued": TR_DOWNLOAD_QUEUED}
_TR_FEATURE = {"uploading": "upload", "upload_queued": "upload",
               "download_queued": "download_queued"}

EM_ISSUE, EM_CONFLICT = "homedrive-issue", "homedrive-conflict"
EM_UPLOAD, EM_DOWNLOAD = "homedrive-upload", "homedrive-download"
EM_PINNED, EM_CACHED = "homedrive-pinned", "homedrive-cached"
EM_OFFLINE = "homedrive-offline"

_ISSUE_TEXT = {"upload_failed": "upload failed", "download_failed": "download failed",
               "conflict_unresolved": "conflict not resolved", "refused": "refused by Drive"}


def clip(text, limit=base.LABEL_MAX):
    return text if len(text) <= limit else text[:limit - 1] + "…"


def label_safe(text, limit=base.LABEL_MAX):
    """Drive names in labels: underscores doubled so none is a mnemonic."""
    return clip(text, limit).replace("_", "__")


def fmt_bytes(n):
    for unit, size in (("TiB", 1 << 40), ("GiB", 1 << 30), ("MiB", 1 << 20)):
        if n >= size:
            v = n / size
            return ("%d %s" % (v, unit)) if v == int(v) or v >= 100 else ("%.1f %s" % (v, unit))
    return "%d KiB" % (n // 1024)


def encode_item(item, features, now):
    """Status item -> (flags, issue, fetched_at, pin_root). Fields the agent
    build does not list in `features` are not drawn (6.6.2)."""
    if not isinstance(item, dict) or item.get("error"):
        return (0, None, now, None)
    flags = 0
    if "pin" in features:
        flags |= _PIN.get(item.get("pin"), 0)
    if "cache" in features:
        flags |= _CACHE.get(item.get("cache"), 0) << 2
    tr = item.get("transfer")
    if tr in _TRANSFER and _TR_FEATURE[tr] in features:
        flags |= _TRANSFER[tr] << 4
    issue = None
    raw = item.get("issue")
    if isinstance(raw, dict) and isinstance(raw.get("code"), str):
        need = "upload_retrying" if raw["code"] == "upload_retrying" else "transfer_errors"
        if need in features:
            issue = (raw["code"], raw.get("tries"), raw.get("message"))
            if raw["code"] == "upload_retrying":
                flags |= 1 << 6
    root = item.get("pin_root") if flags & 3 == PIN_INHERITED else None
    return (flags, issue, now, root if isinstance(root, str) else None)


class Model:
    def __init__(self, clock=time.monotonic):
        self.clock = clock
        self.states = collections.OrderedDict()   # path -> encode_item tuple
        self.live = collections.OrderedDict()     # path -> NautilusFileInfo
        self.copies = collections.OrderedDict()   # (dir, base name) -> {names}
        self.status = "none"    # none | connecting | up | down | unsupported
        self.mount = None
        self.features = frozenset()
        self.refusal = None     # (text, deadline)

    # ---- states
    def get(self, path):
        st = self.states.get(path)
        if st is not None:
            self.states.move_to_end(path)
        return st

    def put(self, path, entry):
        self.states[path] = entry
        self.states.move_to_end(path)
        while len(self.states) > base.STATES_CAP:
            self.states.popitem(last=False)

    # ---- live files and copies
    def see(self, path, file):
        """Record that Nautilus asked about `path`. Returns the live paths
        whose displayed state may have changed (design 6.3, "Order")."""
        fresh = path not in self.live
        self.live[path] = file
        self.live.move_to_end(path)
        while len(self.live) > base.LIVE_CAP:
            self.live.popitem(last=False)
        d, name = posixpath.split(path)
        out = []
        if base.is_old(name):
            key = (d, base.base_of(name)[0])
            names = self.copies.get(key)
            if names is None:
                names = self.copies[key] = set()
                while len(self.copies) > base.COPIES_CAP:
                    self.copies.popitem(last=False)
            if name not in names and len(names) < base.COPIES_PER_KEY:
                names.add(name)
                out.append(posixpath.join(d, key[1]))
        elif fresh:
            out.extend(posixpath.join(d, c) for c in self.copies.get((d, name), ()))
        return [p for p in out if p in self.live]

    def forget_copy(self, path):
        """A change record for an .old.<N> name: drop it from `copies`; the
        file re-registers itself if Nautilus still shows it."""
        d, name = posixpath.split(path)
        if not base.is_old(name):
            return []
        key = (d, base.base_of(name)[0])
        names = self.copies.get(key)
        if not names or name not in names:
            return []
        names.discard(name)
        if not names:
            del self.copies[key]
        return [p for p in (posixpath.join(d, key[1]), path) if p in self.live]

    # ---- presentation (6.4)
    def display(self, path):
        """(emblems, column text) for an in-scope, non-root path."""
        flags, issue = (self.states.get(path) or (0, None))[:2]
        d, name = posixpath.split(path)
        copies = self.copies.get((d, name))
        activity, act_text = None, ""
        tr = (flags >> 4) & 3
        if issue:
            activity = EM_ISSUE
            act_text = ("Upload retrying (try %s)" % issue[1]) if issue[0] == "upload_retrying" else (
                "Sync issue: " + clip(str(issue[2] or _ISSUE_TEXT.get(issue[0], issue[0]))))
        elif copies and not base.is_old(name):
            activity, act_text = EM_CONFLICT, "Conflict (%d older cop%s)" % (len(copies), "y" if len(copies) == 1 else "ies")
        elif base.is_old(name) and self._base_known(d, name):
            activity, act_text = EM_CONFLICT, "Conflict copy"
        elif tr in (TR_UPLOADING, TR_UPLOAD_QUEUED):
            activity = EM_UPLOAD
            act_text = "Uploading" if tr == TR_UPLOADING else "Waiting to upload"
        elif tr == TR_DOWNLOAD_QUEUED:
            activity, act_text = EM_DOWNLOAD, "Waiting to download"
        res, res_text = None, ""
        pin, cache = flags & 3, (flags >> 2) & 3
        if pin == PIN_SELF:
            res, res_text = EM_PINNED, "Pinned"
        elif pin == PIN_INHERITED:
            res, res_text = EM_PINNED, "Pinned (via folder)"
        elif cache == CACHE_FULL:
            res, res_text = EM_CACHED, "Available offline"
        elif cache == CACHE_PARTIAL:
            res_text = "Partly cached"
        elif cache == CACHE_NONE:
            res_text = "Online only"
        emblems = tuple(e for e in (activity, res) if e)
        return emblems, "; ".join(t for t in (act_text, res_text) if t)

    def _base_known(self, d, name):
        b = posixpath.join(d, base.base_of(name)[0])
        return b in self.live or b in self.states

    def root_emblems(self):
        """The mount root entry: only the mount-level emblem (6.4)."""
        reach = (self.mount.get("drive") if isinstance(self.mount, dict) else None) or {}
        reach = reach if isinstance(reach, dict) else {}
        if self.status == "down" or (self.status == "up" and reach.get("reachable") is False
                                      and "drive_reachable" in self.features):
            return (EM_OFFLINE,)
        return ()

    def pin_of(self, path):
        st = self.states.get(path)
        return (st[0] & 3, st[3]) if st else (None, None)

    def issue_of(self, path):
        st = self.states.get(path)
        return st[1] if st else None

    def set_refusal(self, text):
        self.refusal = (text, self.clock() + base.REFUSAL_TTL)

    def live_refusal(self):
        if self.refusal and self.clock() < self.refusal[1]:
            return self.refusal[0]
        return None
