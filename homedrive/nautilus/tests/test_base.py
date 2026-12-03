#!/usr/bin/env python3
import json
import os
import tempfile
import unittest
from unittest import mock

import support
from support import MOUNT, RESOLVED
import hd_base as base


class ScopeTest(unittest.TestCase):
    M = (MOUNT, RESOLVED)

    def test_scope_cases(self):
        home = os.path.expanduser("~")
        cases = [
            ("root", "file", MOUNT, ""),
            ("child", "file", MOUNT + "/a/b.txt", "a/b.txt"),
            ("resolved alias root", "file", RESOLVED, ""),
            ("resolved alias child", "file", RESOLVED + "/x", "x"),
            ("sibling with shared prefix", "file", MOUNT + "2/x", None),
            ("sibling with shared prefix root", "file", MOUNT + "2", None),
            ("nas local_root", "file", home + "/gdrive/a", None),
            ("test tree", "file", "/tmp/hd-test-tree/a", None),
            ("parent of mount", "file", os.path.dirname(MOUNT), None),
            ("not file scheme", "smb", MOUNT + "/a", None),
            ("none path", "file", None, None),
            ("empty path", "file", "", None),
            ("non-utf8 path", "file", MOUNT + "/bad\udcff", None),
            ("dotdot segment", "file", MOUNT + "/a/../b", None),
            ("double slash", "file", MOUNT + "//b", None),
            ("trailing slash", "file", MOUNT + "/a/", None),
            ("nul byte", "file", MOUNT + "/a\x00b", None),
            ("rel length cap + 1", "file", MOUNT + "/" + "a" * (base.MAX_PATH_BYTES + 1), None),
            ("rel length at cap", "file", MOUNT + "/" + "a" * base.MAX_PATH_BYTES, "a" * base.MAX_PATH_BYTES),
        ]
        for name, scheme, path, want in cases:
            with self.subTest(name):
                self.assertEqual(base.scope(scheme, path, self.M), want)

    def test_scope_without_mounts(self):
        self.assertIsNone(base.scope("file", MOUNT + "/a", ()))


class DiscoveryTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp(prefix="hdna")
        self.addCleanup(lambda: __import__("shutil").rmtree(self.dir, ignore_errors=True))

    def write(self, text):
        with open(os.path.join(self.dir, "desktop.json"), "w", encoding="utf-8") as fh:
            fh.write(text)

    def doc(self, **kw):
        d = {"schema": "1.0", "api": "v1", "socket": "/run/x/control.sock",
             "mount_point": MOUNT, "mount_point_resolved": RESOLVED}
        d.update(kw)
        self.write(json.dumps(d))
        return base.load_discovery(self.dir)

    def test_valid(self):
        d = self.doc()
        self.assertEqual(d.mounts, (MOUNT, RESOLVED))
        self.assertEqual(d.socket_path, "/run/x/control.sock")
        self.assertEqual(d.api, "v1")

    def test_same_resolved_is_deduplicated(self):
        self.assertEqual(self.doc(mount_point_resolved=MOUNT).mounts, (MOUNT,))

    def test_mount_root_or_home_is_ignored(self):
        home = os.path.normpath(os.path.expanduser("~"))
        for name, kw in (("slash", {"mount_point": "/", "mount_point_resolved": "/"}),
                         ("home", {"mount_point": home, "mount_point_resolved": home + "/"}),
                         ("relative", {"mount_point": "rel", "mount_point_resolved": None})):
            with self.subTest(name):
                self.assertIsNone(self.doc(**kw))

    def test_too_broad_alias_rejects_the_whole_file(self):
        home = os.path.normpath(os.path.expanduser("~"))
        for name, kw in (("resolved is /", {"mount_point_resolved": "/"}),
                         ("resolved is home", {"mount_point_resolved": home}),
                         ("resolved is ancestor of home", {"mount_point_resolved": os.path.dirname(home)}),
                         ("mount is ancestor of home", {"mount_point": os.path.dirname(home)}),
                         ("mount is /", {"mount_point": "/"})):
            with self.subTest(name):
                self.assertIsNone(self.doc(**kw))

    def test_mount_under_home_is_accepted(self):
        home = os.path.normpath(os.path.expanduser("~"))
        mine = home + "/HomeDrive"
        self.assertEqual(self.doc(mount_point=mine, mount_point_resolved=mine).mounts, (mine,))
        self.assertEqual(self.doc(mount_point=mine, mount_point_resolved="/data/hd/HomeDrive").mounts,
                         (mine, "/data/hd/HomeDrive"))
        self.assertEqual(self.doc(mount_point=mine, mount_point_resolved=None).mounts, (mine,))

    def test_unusable_resolved_alias_is_ignored(self):
        for bad in (None, 3, "relative"):
            with self.subTest(bad):
                self.assertEqual(self.doc(mount_point_resolved=bad).mounts, (MOUNT,))

    def test_home_reached_through_a_symlink_is_rejected(self):
        real = os.path.join(self.dir, "real-home")
        link = os.path.join(self.dir, "link-home")
        os.mkdir(real)
        os.symlink(real, link)
        with mock.patch.dict(os.environ, {"HOME": link}):
            self.assertIsNone(self.doc(mount_point=MOUNT, mount_point_resolved=real))
            self.assertIsNone(self.doc(mount_point=real, mount_point_resolved=MOUNT))

    def test_missing_and_malformed(self):
        self.assertIsNone(base.load_discovery(self.dir))
        for name, text in (("not json", "{"), ("list", "[]"), ("no socket", '{"mount_point":"/m/x"}'),
                           ("relative socket", '{"socket":"c.sock","mount_point":"/m/x"}'),
                           ("socket not str", '{"socket":3,"mount_point":"/m/x"}'),
                           ("empty", "")):
            with self.subTest(name):
                self.write(text)
                self.assertIsNone(base.load_discovery(self.dir))

    def test_runtime_dir_env_override(self):
        cases = [
            ("override wins", {"HOMEDRIVE_RUNTIME_DIR": "/t/rt", "XDG_RUNTIME_DIR": "/run/u"}, "/t/rt"),
            ("xdg runtime", {"XDG_RUNTIME_DIR": "/run/u"}, "/run/u/home-drive"),
            ("xdg state", {"XDG_STATE_HOME": "/s"}, "/s/home-drive/run"),
            ("home fallback", {}, os.path.join(os.path.expanduser("~"), ".local", "state", "home-drive", "run")),
        ]
        for name, env, want in cases:
            with self.subTest(name):
                self.assertEqual(base.runtime_dir(env), want)

    def test_runtime_dir_reads_process_environment(self):
        with mock.patch.dict(os.environ, {"HOMEDRIVE_RUNTIME_DIR": "/t/rt2"}):
            self.assertEqual(base.runtime_dir(), "/t/rt2")


class OldSuffixSharedCasesTest(unittest.TestCase):
    """The same table internal/oldsuffix runs (TestMatcher_SharedCases)."""

    def test_cases(self):
        with open(support.CASES_JSON, encoding="utf-8") as fh:
            cases = json.load(fh)
        self.assertGreater(len(cases), 10)
        for c in cases:
            with self.subTest(c["name"]):
                self.assertEqual(base.is_old(c["path"]), c["is_old"])
                self.assertEqual(base.base_of(c["path"]), (c["base"], c["depth"]))


if __name__ == "__main__":
    unittest.main()
