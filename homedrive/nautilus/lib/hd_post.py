#!/usr/bin/env python3
"""Main-loop delivery, notifications and refusal text (design 6.3, 6.4)."""
import collections
import shutil
import subprocess
from xml.sax.saxutils import escape

import hd_base as base


# POST_INTERVAL_MS is the period of the main-loop drain. Inside Nautilus the
# main thread holds the GIL while it idles in C, so the worker threads only
# run while Python code runs on the main thread: this tick is what lets them
# take the GIL (#236). GLib.idle_add from a worker was tried first and left
# the workers stalled until Nautilus next called into the extension.
POST_INTERVAL_MS = 250


class Poster:
    """Delivers callbacks to the GLib main loop: workers append to a deque
    and a main-loop GLib.timeout_add drains it every POST_INTERVAL_MS. The
    tick runs for as long as Nautilus runs, even with nothing to deliver,
    because it also gives the worker threads their turn at the GIL."""

    def __init__(self, glib, interval_ms=POST_INTERVAL_MS):
        self.glib, self.interval_ms = glib, interval_ms
        self._pending = collections.deque()

    def start(self):
        """Call on the main thread: installs the drain."""
        self.glib.timeout_add(self.interval_ms, self._tick)

    def post(self, fn):
        self._pending.append(fn)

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
