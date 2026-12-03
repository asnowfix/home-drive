#!/usr/bin/env python3
"""Workers, batching, change watcher and agent lifecycle (design 6.3, 6.6).

Three daemon threads (status, action, watcher) own one socket each and never
touch GTK or the model: everything that mutates the model is queued with
`_main` and runs on the main loop through `post`, at most 200 items per
callback. The step methods (`connect_step`, `status_step`, `watch_step`,
`action_step`) each do one unit of work so tests can drive them directly.
"""
import collections
import json
import queue
import shutil
import subprocess
import threading
import time
import urllib.parse
from xml.sax.saxutils import escape

import hd_base as base
import hd_model as mdl
from hd_base import AgentClient, AgentError

_BODY_OVERHEAD = len('{"paths":[]}')


class Poster:
    """Delivers callbacks to the GLib main loop. Mode "idle" uses
    GLib.idle_add from the worker thread (safety unverified, research A6);
    mode "timeout" is the documented fallback: workers append to a deque and
    a main-loop GLib.timeout_add drains it. Select with
    HOMEDRIVE_NAUTILUS_POST=timeout."""

    def __init__(self, glib, mode="idle", interval_ms=100):
        self.glib, self.mode, self.interval_ms = glib, mode, interval_ms
        self._pending = collections.deque()

    def start(self):
        """Call on the main thread (timeout mode installs the drain)."""
        if self.mode == "timeout":
            self.glib.timeout_add(self.interval_ms, self._tick)

    def post(self, fn):
        if self.mode == "timeout":
            self._pending.append(fn)
        else:
            self.glib.idle_add(self._once, fn)

    @staticmethod
    def _once(fn):
        _run(fn)
        return False

    def _tick(self):
        while self._pending:
            _run(self._pending.popleft())
        return True


def _run(fn, *args):
    try:
        fn(*args)
    except Exception:  # a broken callback must not kill the main loop
        base.LOG.exception("homedrive-nautilus: callback failed")


class Notifier:
    """notify-send through an argument list; reaped with poll()."""

    def __init__(self, which=shutil.which, popen=subprocess.Popen):
        self.which, self.popen, self.procs = which, popen, []

    def reap(self):
        self.procs = [p for p in self.procs if p.poll() is None]

    def notify(self, title, body):
        self.reap()
        exe = self.which("notify-send")
        if exe is None or len(self.procs) >= base.NOTIFY_MAX_PROCS:
            base.LOG.warning("homedrive-nautilus: notification dropped")
            return
        try:
            self.procs.append(self.popen(
                [exe, "-a", "HomeDrive", "--", title, escape(body)],
                stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL))
        except OSError:
            base.LOG.warning("homedrive-nautilus: notify-send failed to start")


def refusal_text(kind, status, body):
    """Human text for a refused pin or unpin (409/404/503/...)."""
    body = body if isinstance(body, dict) else {}
    verb = "Not pinned" if kind == "pin" else "Not unpinned"
    if body.get("code") == "pinned_by_ancestor" and body.get("ancestor"):
        return '%s: pinned via "%s"' % (verb, body["ancestor"])
    why = body.get("error") or body.get("code") or "the agent answered %s" % status
    return "%s: %s" % (verb, why)


class Engine:
    def __init__(self, model, discover, post, notifier=None, clock=time.monotonic):
        self.model, self.discover, self.post = model, discover, post
        self.notifier = notifier or Notifier()
        self.clock = clock
        self.mounts = ()              # read by providers, replaced whole
        self.cond = threading.Condition()
        self.queue = collections.deque()      # guarded by cond
        self.inflight, self.dirty = set(), set()   # main loop only
        self.results = collections.deque()
        self._plock = threading.Lock()
        self._pending = False
        self.stop_evt, self.conn_evt = threading.Event(), threading.Event()
        self.actions = queue.Queue()
        self.connected = False        # guarded by cond
        self.mount_dirty = False      # guarded by cond
        self.socket_path = None
        self.epoch, self.since, self.gen = None, 0, 0
        self.last_refetch, self.refetch_kind = float("-inf"), None
        self._sclient, self._timeouts, self._wfail = None, 0, 0
        self._max_batch = base.BATCH_PATHS
        self.threads = []

    # ------------------------------------------------------------ main loop
    def _main(self, fn, *args):
        self.results.append((fn, args))
        with self._plock:
            if self._pending:
                return
            self._pending = True
        self.post(self._drain)

    def _drain(self):
        for _ in range(base.APPLY_PER_CALLBACK):
            try:
                fn, args = self.results.popleft()
            except IndexError:
                break
            _run(fn, *args)
        with self._plock:
            again = bool(self.results)
            self._pending = again
        if again:
            self.post(self._drain)

    def request(self, path):
        """Main loop. Queue `path` for a status fetch unless known or queued."""
        if self.model.status != "up" or path in self.inflight:
            return
        self.inflight.add(path)
        with self.cond:
            self.queue.append(path)
            while len(self.queue) > base.QUEUE_CAP:
                self.inflight.discard(self.queue.popleft())
            self.cond.notify_all()

    def submit(self, kind, paths, message=None):
        """Main loop. Hand a pin, unpin or notification to the action worker."""
        self.actions.put((kind, list(paths), message))

    def _inval(self, path):
        f = self.model.live.get(path)
        if f is not None:
            try:
                f.invalidate_extension_info()
            except Exception:
                self.model.live.pop(path, None)

    def invalidate(self, paths):
        for p in paths:
            self._main(self._inval, p)

    # ------------------------------------------------------------ lifecycle
    def start(self):
        for target in (self._status_loop, self._action_loop, self._watch_loop):
            t = threading.Thread(target=target, daemon=True, name="homedrive-" + target.__name__)
            t.start()
            self.threads.append(t)

    def stop(self):
        self.stop_evt.set()
        self.conn_evt.set()
        self.actions.put(None)
        with self.cond:
            self.cond.notify_all()

    def _set_status(self, status):
        if self.model.status == status:
            return
        self.model.status = status
        if status != "up":
            self.model.states.clear()
            self.inflight.clear()
            self.dirty.clear()
        self.invalidate(list(self.model.live))

    def _on_connected(self, doc):
        self.model.mount = doc
        self.model.features = frozenset(f for f in doc.get("features", ()) if isinstance(f, str))
        self.model.status = "up"
        for p in list(self.model.live):
            self.request(p)
        self.invalidate([""] if "" in self.model.live else [])

    def _go_down(self):
        with self.cond:
            self.connected = False
            self.queue.clear()
            self.cond.notify_all()
        self.conn_evt.clear()
        self.gen += 1
        if self._sclient:
            self._sclient.close()
        self._main(self._set_status, "down")

    # --------------------------------------------------------- status worker
    def _status_loop(self):
        delay = 1
        while not self.stop_evt.is_set():
            if self.connected:
                self.status_step()
            elif self.connect_step():
                delay = 1
            else:   # back off 1, 2, 4 ... 30 s, re-reading the discovery file each time
                self.stop_evt.wait(delay)
                delay = min(delay * 2, base.BACKOFF_MAX)

    def connect_step(self):
        """One reconnect attempt: re-read the discovery file, GET /v1/mount.
        Returns True when connected."""
        disc = self.discover()
        self.mounts = disc.mounts if disc else ()
        if disc is None:
            self._main(self._set_status, "none")
            return False
        if disc.api not in ("", base.API):
            self._main(self._set_status, "unsupported")
            return False
        if self._sclient is not None:
            self._sclient.close()
        self._sclient = AgentClient(disc.socket_path)
        try:
            code, doc = self._sclient.request("GET", "/v1/mount", timeout=base.STATUS_TIMEOUT)
        except AgentError:
            self._main(self._set_status, "down")
            return False
        if code != 200 or not isinstance(doc, dict):
            self._main(self._set_status, "connecting" if code == 503 else "down")
            return False
        if doc.get("api") != base.API:
            self._main(self._set_status, "unsupported")
            return False
        self.socket_path, self.epoch, self.since = disc.socket_path, doc.get("epoch"), doc.get("seq", 0)
        self._timeouts, self._max_batch = 0, base.BATCH_PATHS
        self.gen += 1
        with self.cond:
            self.connected = True
        self._main(self._on_connected, doc)
        self.conn_evt.set()
        return True

    def _take_job(self):
        with self.cond:
            while not self.stop_evt.is_set() and self.connected and not self.queue and not self.mount_dirty:
                self.cond.wait()
            if self.stop_evt.is_set() or not self.connected:
                return None
            if self.mount_dirty:
                self.mount_dirty = False
                return ("mount", None)
            end = self.clock() + base.BATCH_DELAY
            while self.connected and len(self.queue) < self._max_batch and self.clock() < end:
                self.cond.wait(max(end - self.clock(), 0))
            batch, size = [], _BODY_OVERHEAD
            while self.queue and len(batch) < self._max_batch:
                n = len(json.dumps(self.queue[0], ensure_ascii=False).encode("utf-8")) + 1
                if batch and size + n > base.BATCH_BYTES:
                    break
                batch.append(self.queue.popleft())
                size += n
            return ("batch", batch) if batch else None

    def _requeue(self, batch):
        with self.cond:
            self.queue.extendleft(reversed(batch))
            while len(self.queue) > base.QUEUE_CAP:
                self._main(self.inflight.discard, self.queue.popleft())

    def status_step(self):
        job = self._take_job()
        if job is None:
            return
        kind, batch = job
        try:
            if kind == "mount":
                code, doc = self._sclient.request("GET", "/v1/mount", timeout=base.STATUS_TIMEOUT)
            else:
                code, doc = self._sclient.request("POST", "/v1/status", {"paths": batch},
                                                  timeout=base.STATUS_TIMEOUT)
        except AgentError as e:
            self._status_failed(e, kind, batch)
            return
        self._timeouts = 0
        if kind == "mount":
            if code == 200 and isinstance(doc, dict):
                self._main(self._apply_mount, doc)
        elif code == 200 and isinstance(doc, dict) and isinstance(doc.get("items"), list):
            self._main(self._apply_status, batch, doc["items"])
        elif code == 413 and len(batch) > 1:
            self._max_batch = len(batch) // 2   # halve and retry (6.6.3)
            self._requeue(batch)
        else:
            self._main(self._drop, batch)

    def _status_failed(self, err, kind, batch):
        if err.kind == "refused":
            self._go_down()
        elif err.kind == "timeout":
            self._timeouts += 1
            if self._timeouts >= 2:
                self._go_down()
            elif batch:
                self._requeue(batch)
            else:
                self._set_mount_dirty()
        elif batch:
            self._main(self._drop, batch)

    def _set_mount_dirty(self):
        with self.cond:
            self.mount_dirty = True
            self.cond.notify_all()

    def _drop(self, batch):
        self.inflight.difference_update(batch)
        self.dirty.difference_update(batch)

    def _apply_status(self, paths, items):
        if self.model.status != "up":
            return
        now = self.clock()
        for path, item in zip(paths, items):
            self.inflight.discard(path)
            before = self.model.display(path)
            self.model.put(path, mdl.encode_item(item, self.model.features, now))
            if path in self.model.live and self.model.display(path) != before:
                self._inval(path)
            if path in self.dirty:
                self.dirty.discard(path)
                self.request(path)
        self.inflight.difference_update(paths[len(items):])

    def _apply_mount(self, doc):
        if doc.get("api") != base.API:
            self._set_status("unsupported")
            return
        self.model.mount = doc
        self.model.features = frozenset(f for f in doc.get("features", ()) if isinstance(f, str))
        self.invalidate([""] if "" in self.model.live else [])

    # --------------------------------------------------------- change watcher
    def _watch_loop(self):
        while not self.stop_evt.is_set():
            self.watch_step()

    def watch_step(self):
        if not self.connected:
            self.conn_evt.wait()
            return
        if self.refetch_kind and self.clock() - self.last_refetch >= base.RESYNC_MIN_INTERVAL:
            self._main(self._refetch, self.refetch_kind)
        gen = self.gen
        client = getattr(self, "_wclient", None)
        if client is None or client.socket_path != self.socket_path:
            client = self._wclient = AgentClient(self.socket_path)
        url = "/v1/changes?epoch=%s&since=%d&wait=%d" % (
            urllib.parse.quote(str(self.epoch), safe=""), self.since, base.WATCH_WAIT)
        try:
            code, doc = client.request("GET", url, timeout=base.WATCH_WAIT + base.WATCH_EXTRA)
        except AgentError:
            code, doc = None, None
        if gen != self.gen:
            return
        if code != 200 or not isinstance(doc, dict):
            self._wfail += 1
            self.stop_evt.wait(min(2 ** (self._wfail - 1), base.BACKOFF_MAX))
            return
        self._wfail = 0
        self._apply_changes(doc)

    def _apply_changes(self, doc):
        if doc.get("resync"):
            self.epoch = doc.get("epoch", self.epoch)
            self.since = doc.get("seq", self.since)
            self._main(self._refetch, "resync")
            self._set_mount_dirty()
            return
        recs = [r for r in doc.get("changes", ()) if isinstance(r, dict)]
        top = max([self.since, doc.get("seq", 0) if isinstance(doc.get("seq"), int) else 0]
                  + [r["seq"] for r in recs if isinstance(r.get("seq"), int)])
        self.since = top
        for r in recs:
            self._main(self._on_record, r.get("kind"), r.get("path"))

    def _on_record(self, kind, path):
        if kind == "mount":
            self._set_mount_dirty()
        elif kind == "cache":
            self._refetch("cache")
        elif isinstance(path, str) and len(path.encode("utf-8", "replace")) <= base.MAX_PATH_BYTES:
            if kind == "item":
                self._item_changed(path)
            elif kind == "subtree":
                self._subtree_changed(path)

    def _item_changed(self, path):
        self.invalidate(self.model.forget_copy(path))
        if path in self.inflight:
            self.dirty.add(path)
        elif path in self.model.live:
            self.request(path)   # keep the old state until the answer lands
        else:
            self.model.states.pop(path, None)

    def _subtree_changed(self, path):
        pre = path + "/" if path else ""
        for p in [p for p in self.model.states if not path or p == path or p.startswith(pre)]:
            if p not in self.model.live:
                del self.model.states[p]
        for p in [p for p in self.model.live if not path or p == path or p.startswith(pre)]:
            if p in self.inflight:
                self.dirty.add(p)
            else:
                self.request(p)

    def _refetch(self, kind):
        """Re-request every live item; at most once per RESYNC_MIN_INTERVAL.
        A resync keeps displayed states until their answers land, so a state
        that vanished is still repainted (an eviction would hide the change)."""
        now = self.clock()
        if now - self.last_refetch < base.RESYNC_MIN_INTERVAL:
            self.refetch_kind = "resync" if "resync" in (kind, self.refetch_kind) else kind
            return
        self.last_refetch, self.refetch_kind = now, None
        if kind == "resync":
            for p in [p for p in self.model.states if p not in self.model.live]:
                del self.model.states[p]
        for p in list(self.model.live):
            if p in self.inflight:
                self.dirty.add(p)
            else:
                self.request(p)

    # --------------------------------------------------------- action worker
    def _action_loop(self):
        while not self.stop_evt.is_set():
            self.action_step()

    def action_step(self):
        self.notifier.reap()
        try:
            job = self.actions.get(timeout=1 if self.notifier.procs else None)
        except queue.Empty:
            return
        if job is None:
            return
        kind, paths, message = job
        if kind == "notify":
            self.notifier.notify("HomeDrive", message or "")
            return
        client = AgentClient(self.socket_path) if self.socket_path else None
        text = None
        try:
            if client is None:
                raise AgentError("refused")
            code, body = client.request("POST", "/v1/" + kind, {"paths": paths}, timeout=base.ACTION_TIMEOUT)
            if code != 200:
                text = refusal_text(kind, code, body)
        except AgentError:
            text = "%s: agent did not answer" % ("Not pinned" if kind == "pin" else "Not unpinned")
            code, body = None, None
        finally:
            if client:
                client.close()
        if text:
            self._main(self.model.set_refusal, text)
            self.notifier.notify("HomeDrive", text)
        else:
            self._main(self._action_done, paths, body)

    def _action_done(self, paths, body):
        if isinstance(body, dict) and isinstance(self.model.mount, dict) and \
                isinstance(body.get("pinned_bytes"), int):
            self.model.mount.setdefault("cache", {})["pinned_bytes"] = body["pinned_bytes"]
        for p in paths:
            self._item_changed(p)
