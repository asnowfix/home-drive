#!/usr/bin/env python3
"""Main-loop delivery, notifications and refusal text (design 6.3, 6.4)."""
import collections
import shutil
import subprocess
from xml.sax.saxutils import escape

import hd_base as base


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
        run_safely(fn)
        return False

    def _tick(self):
        while self._pending:
            run_safely(self._pending.popleft())
        return True


def run_safely(fn, *args):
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
