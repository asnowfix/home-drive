#!/usr/bin/env python3
"""Pure-Python half of the HomeDrive Nautilus extension (design 6.2-6.4).

Path scoping, discovery, the Unix-socket HTTP client and the .old.<N> rule.
No gi import, no Nautilus: everything here is testable on any host. Nothing
here may touch the filesystem under the mount.
"""
import http.client
import json
import logging
import os
import posixpath
import socket

API = "v1"
LOG = logging.getLogger("homedrive_nautilus")
DEBUG = os.environ.get("HOMEDRIVE_NAUTILUS_DEBUG") == "1"
if DEBUG:
    logging.basicConfig(level=logging.INFO)

# Caps (design 6.3, 6.6.3). Every one is a named constant, tested at cap + 1.
STATES_CAP = 20000
LIVE_CAP = 5000
COPIES_CAP = 5000
COPIES_PER_KEY = 16
QUEUE_CAP = 5000
BATCH_PATHS = 500
BATCH_BYTES = 768 * 1024
BATCH_DELAY = 0.05
APPLY_PER_CALLBACK = 200
PIN_MAX_ITEMS = 100
LABEL_MAX = 60
MAX_PATH_BYTES = 4096
STATUS_TIMEOUT = 5
ACTION_TIMEOUT = 25
WATCH_WAIT = 25
WATCH_EXTRA = 5
RESYNC_MIN_INTERVAL = 10
BACKOFF_MAX = 30
REFUSAL_TTL = 60
NOTIFY_MAX_PROCS = 4
COLUMN = "homedrive_status"


def dbg(fmt, *args):
    """Path logging, only with HOMEDRIVE_NAUTILUS_DEBUG=1."""
    if DEBUG:
        LOG.info(fmt, *args)


# ---------------------------------------------------------------- discovery

def runtime_dir(env=None):
    env = os.environ if env is None else env
    if env.get("HOMEDRIVE_RUNTIME_DIR"):
        return env["HOMEDRIVE_RUNTIME_DIR"]
    if env.get("XDG_RUNTIME_DIR"):
        return os.path.join(env["XDG_RUNTIME_DIR"], "home-drive")
    state = env.get("XDG_STATE_HOME") or os.path.join(os.path.expanduser("~"), ".local", "state")
    return os.path.join(state, "home-drive", "run")


class Discovery:
    """The parsed desktop.json: where the socket is and what M is."""

    def __init__(self, socket_path, mounts, api):
        self.socket_path, self.mounts, self.api = socket_path, mounts, api


def _clean_mount(value):
    if not isinstance(value, str) or not value.startswith("/"):
        return None
    return posixpath.normpath(value)


def _too_broad(mount, homes):
    """"/", $HOME, or any ancestor of $HOME would put the whole home in scope."""
    return mount in ("/", "//") or any(h == mount or h.startswith(mount + "/") for h in homes)


def load_discovery(rdir):
    """Read <rdir>/desktop.json once. None when missing or malformed."""
    try:
        with open(os.path.join(rdir, "desktop.json"), encoding="utf-8") as fh:
            doc = json.load(fh)
        sock = doc["socket"]
        if not isinstance(sock, str) or not sock.startswith("/"):
            return None
        home = posixpath.normpath(os.path.expanduser("~"))
        homes = {home, posixpath.normpath(os.path.realpath(home))}
        mounts = []
        for key in ("mount_point", "mount_point_resolved"):
            m = _clean_mount(doc.get(key))
            if m and _too_broad(m, homes):
                return None   # design 6.2: the whole file is ignored, aliases included
            if m is None and key == "mount_point":
                return None
            if m and m not in mounts:
                mounts.append(m)
        return Discovery(sock, tuple(mounts), str(doc.get("api", "")))
    except (OSError, ValueError, KeyError, TypeError, AttributeError):
        return None


def scope(uri_scheme, path, mounts):
    """Lexical scoping (6.2). Returns the path relative to M ("" is the
    root), or None when out of scope. Never touches the filesystem."""
    if uri_scheme != "file" or not path or not mounts:
        return None
    try:
        path.encode("utf-8")
    except UnicodeError:
        return None
    for m in mounts:
        if path == m:
            return ""
        if path.startswith(m + "/"):
            rel = path[len(m) + 1:]
            if len(rel.encode("utf-8")) > MAX_PATH_BYTES or "\x00" in rel:
                return None
            if any(seg in ("", ".", "..") for seg in rel.split("/")):
                return None
            return rel
    return None


# --------------------------------------------------------------- .old.<N>

_PRE = ".old."
_INT64_MAX = 2 ** 63 - 1
_MAX_DEPTH = 64


def trim_one(path):
    """Port of oldsuffix.Matcher.TrimOne for the fixed ".old.%d" format.
    Returns the base, or None when path has no well-formed suffix."""
    i = path.rfind(_PRE)
    if i < 0:
        return None
    digits = path[i + len(_PRE):]
    if not digits or not (digits.isascii() and digits.isdigit()):
        return None
    if len(digits) > 1 and digits[0] == "0":
        return None
    if not 1 <= int(digits) <= _INT64_MAX:
        return None
    return path[:i] or None


def is_old(path):
    return trim_one(path) is not None


def base_of(path):
    """Port of oldsuffix.Matcher.Base: (base, depth)."""
    depth = 0
    while depth < _MAX_DEPTH:
        nxt = trim_one(path)
        if nxt is None:
            break
        path, depth = nxt, depth + 1
    return path, depth


# ------------------------------------------------------------- HTTP client

class AgentError(Exception):
    """kind: "refused" (cannot connect or connection broken), "timeout",
    or "bad" (the agent answered with something that is not JSON)."""

    def __init__(self, kind):
        super().__init__(kind)
        self.kind = kind


class _UnixConn(http.client.HTTPConnection):
    def __init__(self, path, timeout):
        super().__init__("localhost", timeout=timeout)
        self._path = path

    def connect(self):
        s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            s.settimeout(self.timeout)
            s.connect(self._path)
        except BaseException:
            s.close()
            raise
        self.sock = s


class AgentClient:
    """One keep-alive connection to the control socket. Each worker thread
    owns its own instance; instances are not thread-safe."""

    def __init__(self, socket_path):
        self.socket_path = socket_path
        self._conn = None

    def close(self):
        if self._conn is not None:
            self._conn.close()
            self._conn = None

    def request(self, method, path, body=None, timeout=STATUS_TIMEOUT):
        """Return (status, decoded JSON or None). Raises AgentError."""
        data = None if body is None else json.dumps(body, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
        headers = {"Content-Type": "application/json"} if data is not None else {}
        try:
            if self._conn is None:
                self._conn = _UnixConn(self.socket_path, timeout)
            self._conn.timeout = timeout
            if self._conn.sock is not None:
                self._conn.sock.settimeout(timeout)
            self._conn.request(method, path, body=data, headers=headers)
            resp = self._conn.getresponse()
            raw = resp.read()
        except (TimeoutError, socket.timeout):
            self.close()
            raise AgentError("timeout")
        except (OSError, http.client.HTTPException):
            self.close()
            raise AgentError("refused")
        try:
            return resp.status, (json.loads(raw) if raw else None)
        except ValueError:
            if resp.status == 200:
                self.close()
                raise AgentError("bad")
            return resp.status, None   # keep the status of a non-JSON error body
