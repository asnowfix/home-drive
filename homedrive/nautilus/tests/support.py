#!/usr/bin/env python3
"""Shared test fixtures: a fake agent on a Unix socket and fake Nautilus files.

The fake agent implements the control API v1 of design 6.6 closely enough for
the client; it never starts a real homedrive agent.
"""
import http.server
import importlib.util
import json
import os
import shutil
import socketserver
import sys
import tempfile
import threading
import unittest

_HERE = os.path.dirname(os.path.abspath(__file__))
NAUTILUS_DIR = os.path.dirname(_HERE)
LIB_DIR = os.path.join(NAUTILUS_DIR, "lib")
REPO_ROOT = os.path.dirname(os.path.dirname(NAUTILUS_DIR))
CASES_JSON = os.path.join(REPO_ROOT, "homedrive", "internal", "oldsuffix", "testdata", "cases.json")
for _p in (LIB_DIR,):
    if _p not in sys.path:
        sys.path.insert(0, _p)

import hd_base as base  # noqa: E402
import hd_engine  # noqa: E402
import hd_model  # noqa: E402
import hd_model as mdl  # noqa: E402

MOUNT = "/mnt/hd-test/HomeDrive"
RESOLVED = "/data/hd-test/HomeDrive"
FEATURES = ["pin", "cache", "upload", "upload_retrying", "download_queued"]


def load_extension():
    spec = importlib.util.spec_from_file_location(
        "homedrive_nautilus_under_test", os.path.join(NAUTILUS_DIR, "homedrive_nautilus.py"))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def mount_doc(**kw):
    doc = {"schema": "1.0", "api": "v1", "epoch": "e1", "seq": 10, "state": "mounted",
           "features": list(FEATURES), "drive": {"reachable": None},
           "quota": {"used_bytes": 1 << 40, "total_bytes": 2 << 40},
           "cache": {"used_bytes": 120 << 30, "cap_bytes": 256 << 30,
                     "pinned_bytes": 40 << 30, "pin_limit_bytes": 205 << 30},
           "uploads": {"queued": 3, "in_progress": 1, "retrying": 0}}
    doc.update(kw)
    return doc


class _Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *a):
        pass

    def _serve(self):
        n = int(self.headers.get("Content-Length") or 0)
        raw_in = self.rfile.read(n) if n else b""
        body = json.loads(raw_in) if n else None
        self.server.agent.sizes.append((self.path.split("?")[0], n))
        status, obj = self.server.agent.handle(self.command, self.path, body)
        raw = obj.encode() if isinstance(obj, str) else json.dumps(obj).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    do_GET = do_POST = _serve


class _Server(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    daemon_threads = True

    def handle_error(self, request, client_address):
        pass   # clients that time out on purpose leave broken pipes behind


class FakeAgent:
    def __init__(self):
        self.dir = tempfile.mkdtemp(prefix="hdna")
        self.sock = os.path.join(self.dir, "control.sock")
        self.mount = mount_doc()
        self.items = {}              # path -> status item override
        self.max_paths = base.BATCH_PATHS
        self.status_delay = 0
        self.pin_reply = (200, {"pinned": [], "pinned_bytes": 1, "pin_limit_bytes": 2})
        self.pin_delay = 0
        self.changes = []            # queued /v1/changes replies
        self.requests = []
        self.sizes = []              # (route, request body bytes as received)
        self.plain_errors = False    # answer 413 with a text/plain body
        self.lock = threading.Lock()
        self.release = threading.Event()
        self.server = _Server(self.sock, _Handler)
        self.server.agent = self
        threading.Thread(target=self.server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True).start()

    def close(self):
        self.release.set()
        self.server.shutdown()
        self.server.server_close()
        shutil.rmtree(self.dir, ignore_errors=True)

    def write_discovery(self, **kw):
        doc = {"schema": "1.0", "api": "v1", "socket": self.sock,
               "mount_point": MOUNT, "mount_point_resolved": RESOLVED}
        doc.update(kw)
        with open(os.path.join(self.dir, "desktop.json"), "w", encoding="utf-8") as fh:
            json.dump(doc, fh)

    def handle(self, method, path, body):
        with self.lock:
            self.requests.append((method, path, body))
        route = path.split("?")[0]
        if route == "/v1/mount":
            return 200, self.mount
        if route == "/v1/status":
            if self.status_delay:
                self.release.wait(self.status_delay)
            if len(body["paths"]) > self.max_paths:
                return 413, ("too big" if self.plain_errors else {"error": "too big", "code": "batch_too_large"})
            return 200, {"epoch": "e1", "seq": 10, "items": [
                self.items.get(p, {"path": p, "pin": None, "cache": "none"}) for p in body["paths"]]}
        if route in ("/v1/pin", "/v1/unpin"):
            if self.pin_delay:
                self.release.wait(self.pin_delay)
            return self.pin_reply
        if route == "/v1/changes":
            with self.lock:
                reply = self.changes.pop(0) if self.changes else None
            if reply is None:
                self.release.wait(0.05)
                reply = {"epoch": "e1", "seq": self.mount["seq"], "resync": False, "changes": []}
            return 200, reply
        return 404, {"error": "no", "code": "not_found"}

    def calls(self, route):
        with self.lock:
            return [r for r in self.requests if r[1].split("?")[0] == route]


class FakeNotifier:
    def __init__(self):
        self.sent = []

    def reap(self):
        pass

    @property
    def procs(self):
        return []

    def notify(self, title, body):
        self.sent.append((title, body))


class FakeLoc:
    def __init__(self, path):
        self.path = path

    def get_path(self):
        return self.path


class FakeFile:
    def __init__(self, path, scheme="file"):
        self.path, self.scheme = path, scheme
        self.emblems, self.attrs, self.invalidated = [], {}, 0

    def get_uri_scheme(self):
        return self.scheme

    def get_location(self):
        return FakeLoc(self.path)

    def add_emblem(self, name):
        self.emblems.append(name)

    def add_string_attribute(self, name, value):
        self.attrs[name] = value

    def invalidate_extension_info(self):
        self.invalidated += 1


class Harness:
    """An engine whose main-loop callbacks run only when pump() is called."""

    def __init__(self, agent, notifier=None):
        self.agent = agent
        self.model = hd_model.Model()
        self.posted = []
        self.notifier = notifier or FakeNotifier()
        self.engine = hd_engine.Engine(
            self.model, lambda: base.load_discovery(agent.dir), self.posted.append, notifier=self.notifier)

    def close(self):
        for c in (self.engine._sclient, getattr(self.engine, "_wclient", None)):
            if c is not None and hasattr(c, "close"):
                c.close()

    def pump(self):
        while self.posted:
            self.posted.pop(0)()

    def connect(self):
        ok = self.engine.connect_step()
        self.pump()
        return ok

    def fetch(self):
        """One status round trip, then apply it."""
        self.engine.status_step()
        self.pump()


class EngineCase(unittest.TestCase):
    def setUp(self):
        self.agent = FakeAgent()
        self.addCleanup(self.agent.close)
        self.agent.write_discovery()
        self.h = Harness(self.agent)
        self.addCleanup(lambda: self.h.close())
        self.e, self.m = self.h.engine, self.h.model

    def up(self):
        self.assertTrue(self.h.connect())
        self.assertEqual(self.m.status, "up")

    def see(self, *paths):
        for p in paths:
            self.m.see(p, FakeFile(MOUNT + "/" + p))


ext = load_extension()


class Rig:
    """A Logic over an engine whose main-loop callbacks are collected."""

    def __init__(self, status="up"):
        self.model = mdl.Model()
        self.posted = []
        self.engine = hd_engine.Engine(self.model, lambda: None, self.posted.append,
                                       notifier=FakeNotifier())
        self.engine.mounts = (MOUNT, RESOLVED)
        self.model.status = status
        self.model.mount = mount_doc()
        self.model.features = frozenset(FEATURES)
        self.logic = ext.Logic(self.engine)

    def pump(self):
        while self.posted:
            self.posted.pop(0)()

    def file(self, rel, scheme="file", root=MOUNT):
        return FakeFile(root + "/" + rel if rel else root, scheme)

    def state(self, rel, **item):
        self.model.put(rel, mdl.encode_item(item, self.model.features, 0))

    def labels(self, entries):
        return [(l, s) for l, s, _ in entries]
