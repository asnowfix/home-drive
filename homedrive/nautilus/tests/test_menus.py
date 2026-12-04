#!/usr/bin/env python3
import builtins
import json
import os
import posixpath
import socket
import subprocess
import unittest
from unittest import mock

import support
from support import FakeFile, MOUNT, RESOLVED, Rig, ext
import hd_base as base
import hd_engine
import hd_model as mdl


class MenuTest(unittest.TestCase):
    def test_no_menu_outside_scope_or_on_the_root_or_without_discovery(self):
        r = Rig()
        self.assertEqual(r.logic.file_entries([r.file("a", root="/tmp")]), [])
        self.assertEqual(r.logic.file_entries([r.file("")]), [])
        r.state("a")
        self.assertEqual(r.logic.file_entries([r.file("a"), r.file("b", root="/tmp")]), [])
        self.assertEqual(r.logic.background_entries(r.file("x", root="/tmp")), [])
        self.assertEqual(Rig("none").logic.file_entries([Rig().file("a")]), [])

    def test_degraded_states_are_one_insensitive_item(self):
        for status, label in (("down", "HomeDrive: agent not running"),
                              ("unsupported", "HomeDrive: agent version not supported"),
                              ("connecting", "HomeDrive: loading…")):
            r = Rig(status)
            self.assertEqual(r.labels(r.logic.file_entries([r.file("a")])), [(label, False)], status)
            self.assertEqual(r.labels(r.logic.background_entries(r.file(""))), [(label, False)], status)

    def test_unknown_state_is_loading_and_enqueues_the_path(self):
        r = Rig()
        self.assertEqual(r.labels(r.logic.file_entries([r.file("a")])), [("HomeDrive: loading…", False)])
        self.assertEqual(list(r.engine.queue), ["a"])
        r.logic.file_entries([r.file("a")])
        self.assertEqual(list(r.engine.queue), ["a"])     # not enqueued twice

    def test_pin_and_unpin_items(self):
        r = Rig()
        r.state("free")
        r.state("mine", pin="self")
        r.state("via", pin="inherited", pin_root="Doc_s")
        cases = [
            ("unpinned", ["free"], [("Keep offline (pin)", True)]),
            ("self pinned", ["mine"], [("Remove offline pin", True)]),
            ("mixed", ["free", "mine"], [("Keep offline (pin)", True), ("Remove offline pin", True)]),
            ("inherited", ["via"], [('Pinned via "Doc__s"', False)]),
        ]
        for name, rels, want in cases:
            with self.subTest(name):
                self.assertEqual(r.labels(r.logic.file_entries([r.file(p) for p in rels])), want)

    def test_menu_callbacks_submit_only_the_relevant_paths(self):
        r = Rig()
        r.state("free")
        r.state("mine", pin="self")
        entries = r.logic.file_entries([r.file("free"), r.file("mine")])
        entries[0][2]()
        entries[1][2]()
        self.assertEqual(r.engine.actions.get_nowait(), ("pin", ["free"], None))
        self.assertEqual(r.engine.actions.get_nowait(), ("unpin", ["mine"], None))

    def test_pin_space_full(self):
        r = Rig()
        r.state("free")
        r.model.mount["cache"].update(pinned_bytes=205 << 30, pin_limit_bytes=205 << 30)
        self.assertEqual(r.labels(r.logic.file_entries([r.file("free")])),
                         [("Keep offline (pin space full: 205 of 205 GiB)", False)])
        r.model.mount["cache"]["pinned_bytes"] = (205 << 30) - 1
        self.assertTrue(r.logic.file_entries([r.file("free")])[0][1])

    def test_sync_issue_lines_and_details(self):
        r = Rig()
        r.model.features = frozenset(support.FEATURES + ["transfer_errors"])
        r.state("a_b.txt", issue={"code": "upload_failed", "message": "x" * 100})
        entries = r.logic.file_entries([r.file("a_b.txt")])
        self.assertEqual(entries[1][0], "Sync issue: " + "x" * 59 + "…")
        self.assertFalse(entries[1][1])
        self.assertEqual(entries[2][0], "Show sync issue details")
        entries[2][2]()
        self.assertEqual(r.engine.actions.get_nowait(),
                         ("notify", [], 'Sync issue on "a_b.txt": ' + "x" * 100))

    def test_sync_issue_without_message_uses_the_code(self):
        r = Rig()
        r.state("a", issue={"code": "upload_retrying", "tries": 3, "message": None})
        self.assertEqual(r.logic.file_entries([r.file("a")])[1][0], "Sync issue: upload retrying (try 3)")

    def test_last_refusal_line_for_sixty_seconds(self):
        r = Rig()
        now = [0.0]
        r.model.clock = lambda: now[0]
        r.state("a")
        r.model.set_refusal('Not pinned: "Photos" needs 180 GiB')
        self.assertIn(('Last pin refused: Not pinned: "Photos" needs 180 GiB', False),
                      r.labels(r.logic.file_entries([r.file("a")])))
        now[0] = base.REFUSAL_TTL
        self.assertFalse([l for l, _ in r.labels(r.logic.file_entries([r.file("a")]))
                          if l.startswith("Last pin refused")])

    def test_background_menu_has_mount_lines(self):
        r = Rig()
        r.state("dir")
        labels = [l for l, s in r.labels(r.logic.background_entries(r.file("dir")))]
        self.assertEqual(labels, ["Keep offline (pin)", "Cache 120 of 256 GiB, pinned 40 GiB",
                                  "Drive 1 of 2 TiB used", "3 uploads waiting"])
        root = r.labels(r.logic.background_entries(r.file("")))
        self.assertEqual([l for l, _ in root][0], "Cache 120 of 256 GiB, pinned 40 GiB")
        self.assertTrue(all(not s for _, s in root))

    def test_background_menu_without_quota_or_uploads(self):
        r = Rig()
        r.model.mount.update(quota=None, uploads={"queued": 0})
        labels = [l for l, _, _ in r.logic.background_entries(r.file(""))]
        self.assertEqual(labels, ["Cache 120 of 256 GiB, pinned 40 GiB"])

    def test_build_menu_makes_one_submenu(self):
        nautilus = mock.Mock()
        calls = []
        entries = [("A", True, lambda: calls.append("a")), ("B", False, None)]
        out = ext.build_menu(nautilus, entries, ext.MENU_FILE)
        self.assertEqual(len(out), 1)
        top = nautilus.MenuItem.return_value
        top.set_submenu.assert_called_once_with(nautilus.Menu.return_value)
        sub = nautilus.Menu.return_value
        self.assertEqual(sub.append_item.call_count, 2)
        first = nautilus.MenuItem.call_args_list[1].kwargs
        self.assertEqual((first["label"], first["sensitive"]), ("A", True))
        handler = nautilus.MenuItem.return_value.connect.call_args[0][1]
        handler(object())
        self.assertEqual(calls, ["a"])
        self.assertEqual(nautilus.MenuItem.return_value.connect.call_count, 1)   # B has no callback
        self.assertEqual(ext.build_menu(nautilus, [], ext.MENU_FILE), [])

    def test_file_and_background_menus_never_share_item_names(self):
        """Nautilus 50 builds both menus for one right-click and keys actions
        by item name: a shared name runs the folder's action from the file's
        entry (#237)."""
        def names(scope):
            nautilus = mock.Mock()
            ext.build_menu(nautilus, [("A", True, lambda: None), ("B", True, lambda: None)], scope)
            return {c.kwargs["name"] for c in nautilus.MenuItem.call_args_list}
        file_names, bg_names = names(ext.MENU_FILE), names(ext.MENU_BACKGROUND)
        self.assertEqual(len(file_names), 3)
        self.assertEqual(len(bg_names), 3)
        self.assertEqual(file_names & bg_names, set())


class MenuActionTest(unittest.TestCase):
    def test_a_failing_menu_callback_does_not_escape_into_nautilus(self):
        nautilus = mock.Mock()

        def boom():
            raise RuntimeError("x")

        ext.build_menu(nautilus, [("A", True, boom)], ext.MENU_FILE)
        handler = nautilus.MenuItem.return_value.connect.call_args[0][1]
        with self.assertLogs(base.LOG, "ERROR"):
            handler(object())


class NoIOGuardTest(unittest.TestCase):
    """Every provider method runs while sockets, open() and the stat family
    raise: the providers answer from the model and never do I/O (6.3)."""

    def test_providers_do_no_io(self):
        r = Rig()
        r.model.features = frozenset(support.FEATURES + ["transfer_errors"])
        r.state("known", pin="self", cache="full")
        r.state("issue", issue={"code": "upload_failed", "message": "boom"})
        r.state("f.md")
        r.model.set_refusal("Not pinned: x")
        files = [r.file(p) for p in ("known", "issue", "unknown", "f.md", "f.md.old.1", "sub/new")]
        extras = [r.file("", root=MOUNT), r.file("x", root="/tmp"), FakeFile(MOUNT + "/s", "smb")]
        nautilus = mock.Mock()

        def boom(*a, **kw):
            raise AssertionError("I/O attempted by a provider")

        with mock.patch.object(socket, "socket", boom), mock.patch.object(builtins, "open", boom), \
                mock.patch.object(os, "stat", boom), mock.patch.object(os, "lstat", boom), \
                mock.patch.object(os.path, "realpath", boom), mock.patch.object(subprocess, "Popen", boom):
            for f in files + extras:
                r.logic.update_file_info(f)
            ext.build_menu(nautilus, r.logic.file_entries(files[:2]), ext.MENU_FILE)
            ext.build_menu(nautilus, r.logic.file_entries(files), ext.MENU_FILE)
            ext.build_menu(nautilus, r.logic.file_entries(extras), ext.MENU_FILE)
            ext.build_menu(nautilus, r.logic.background_entries(r.file("sub")), ext.MENU_BACKGROUND)
            ext.build_menu(nautilus, r.logic.background_entries(r.file("")), ext.MENU_BACKGROUND)
            for status in ("down", "unsupported", "connecting", "none"):
                r.model.status = status
                r.logic.update_file_info(r.file("known"))
                r.logic.file_entries(files)
                r.logic.background_entries(r.file("sub"))


class CreateLogicTest(unittest.TestCase):
    def test_reads_the_discovery_file_once_and_starts_three_workers(self):
        agent = support.FakeAgent()
        self.addCleanup(agent.close)
        agent.write_discovery()
        glib = mock.Mock()
        logic = ext.create_logic(glib, {"HOMEDRIVE_RUNTIME_DIR": agent.dir})
        self.addCleanup(lambda: [t.join(2) for t in logic.engine.threads])
        self.addCleanup(logic.engine.stop)
        self.assertEqual(logic.engine.mounts, (MOUNT, RESOLVED))
        self.assertEqual(len(logic.engine.threads), 3)
        glib.timeout_add.assert_called_once()    # the main-loop drain (#236)
        glib.idle_add.assert_not_called()

    def test_module_imports_without_gi(self):
        if ext.Nautilus is not None:
            self.skipTest("python3-nautilus is installed on this host")
        self.assertIsNone(ext.Nautilus)
        self.assertFalse(hasattr(ext, "HomeDriveProvider"))


if __name__ == "__main__":
    unittest.main()
