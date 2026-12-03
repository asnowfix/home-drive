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


class LibPathTest(unittest.TestCase):
    def test_env_override_beats_sibling_lib(self):
        import sys
        import tempfile
        with tempfile.TemporaryDirectory() as d:
            saved = list(sys.path)
            sys.path[:] = [p for p in sys.path if p != support.LIB_DIR]
            try:
                with mock.patch.dict(os.environ, {"HOMEDRIVE_NAUTILUS_LIB": d}):
                    support.load_extension()
                self.assertEqual(sys.path[0], d)
                self.assertIn(support.LIB_DIR, sys.path)
                self.assertLess(sys.path.index(d), sys.path.index(support.LIB_DIR))
            finally:
                sys.path[:] = saved


class DisplayTest(unittest.TestCase):
    def display(self, item, features=None):
        m = mdl.Model()
        m.features = frozenset(support.FEATURES if features is None else features)
        m.put("f", mdl.encode_item(item, m.features, 0))
        return m.display("f")

    def test_table(self):
        retry = {"code": "upload_retrying", "op": "upload", "tries": 3, "message": None}
        cases = [
            ("nothing known", {}, ((), "")),
            ("not cached", {"cache": "none"}, ((), "Online only")),
            ("partly cached", {"cache": "partial"}, ((), "Partly cached")),
            ("fully cached", {"cache": "full"}, (("homedrive-cached",), "Available offline")),
            ("pinned", {"pin": "self", "cache": "full"}, (("homedrive-pinned",), "Pinned")),
            ("pinned via folder", {"pin": "inherited", "pin_root": "Docs"},
             (("homedrive-pinned",), "Pinned (via folder)")),
            ("uploading", {"transfer": "uploading", "cache": "full"},
             (("homedrive-upload", "homedrive-cached"), "Uploading; Available offline")),
            ("waiting to upload", {"transfer": "upload_queued"}, (("homedrive-upload",), "Waiting to upload")),
            ("waiting to download", {"transfer": "download_queued", "pin": "self"},
             (("homedrive-download", "homedrive-pinned"), "Waiting to download; Pinned")),
            ("retrying beats upload", {"transfer": "upload_queued", "issue": retry},
             (("homedrive-issue",), "Upload retrying (try 3)")),
            ("issue with reason", {"issue": {"code": "upload_failed", "message": "quota exceeded"}},
             None),
        ]
        feats = support.FEATURES + ["transfer_errors"]
        for name, item, want in cases:
            with self.subTest(name):
                got = self.display(item, feats)
                if want is None:
                    self.assertEqual(got, (("homedrive-issue",), "Sync issue: quota exceeded"))
                else:
                    self.assertEqual(got, want)

    def test_features_gate_what_is_drawn(self):
        item = {"pin": "self", "cache": "full", "transfer": "uploading",
                "issue": {"code": "upload_failed", "message": "x"}}
        self.assertEqual(self.display(item, ["pin"]), (("homedrive-pinned",), "Pinned"))
        self.assertEqual(self.display(item, ["cache"]), (("homedrive-cached",), "Available offline"))
        self.assertEqual(self.display(item, ["upload"]), (("homedrive-upload",), "Uploading"))
        self.assertEqual(self.display(item, []), ((), ""))

    def test_invalid_path_item_is_empty(self):
        self.assertEqual(self.display({"path": "f", "error": "invalid_path"}), ((), ""))

    def test_long_issue_reason_is_cut_at_sixty(self):
        e, text = self.display({"issue": {"code": "upload_failed", "message": "m" * 200}},
                               support.FEATURES + ["transfer_errors"])
        self.assertEqual(len(text), len("Sync issue: ") + base.LABEL_MAX)

    def test_mount_root_entry(self):
        m = mdl.Model()
        for status, mount, want in (("down", None, ("homedrive-offline",)), ("up", None, ()),
                                    ("none", None, ()), ("unsupported", None, ()),
                                    ("up", {"drive": {"reachable": False}}, ())):
            m.status, m.mount = status, mount
            self.assertEqual(m.root_emblems(), want, (status, mount))
        m.status, m.mount, m.features = "up", {"drive": {"reachable": False}}, frozenset(["drive_reachable"])
        self.assertEqual(m.root_emblems(), ("homedrive-offline",))


class CopiesTest(unittest.TestCase):
    def cases(self):
        with open(support.CASES_JSON, encoding="utf-8") as fh:
            # a base that is itself an .old.<N> name (the depth-cap case) is a copy, not a base
            return [c for c in json.load(fh) if c["is_old"] and not c["path"].startswith("/")
                    and not base.is_old(c["base"])]

    def test_shared_cases_in_either_arrival_order(self):
        for c in self.cases():
            d, name = posixpath.split(c["path"])
            basepath = posixpath.join(d, base.base_of(name)[0])
            for order in ("base first", "copy first"):
                with self.subTest(c["name"], order=order):
                    m = mdl.Model()
                    b, k = FakeFile("b"), FakeFile("k")
                    seq = [(basepath, b), (c["path"], k)]
                    if order == "copy first":
                        seq.reverse()
                    invalidate = []
                    for p, f in seq:
                        invalidate.append(m.see(p, f))
                    # whichever arrives second invalidates the other
                    self.assertEqual(invalidate[0], [])
                    self.assertEqual(invalidate[1], [seq[0][0]])
                    self.assertEqual(m.display(basepath), (("homedrive-conflict",), "Conflict (1 older copy)"))
                    self.assertEqual(m.display(c["path"]), (("homedrive-conflict",), "Conflict copy"))

    def test_copy_without_a_known_base_is_not_a_copy(self):
        m = mdl.Model()
        m.see("budget.old.2", FakeFile("x"))
        self.assertEqual(m.display("budget.old.2"), ((), ""))

    def test_base_known_only_through_states_still_makes_a_copy(self):
        m = mdl.Model()
        m.put("f.md", (0, None, 0, None))
        m.see("f.md.old.1", FakeFile("x"))
        self.assertEqual(m.display("f.md.old.1")[1], "Conflict copy")

    def test_two_copies_and_nested_suffix_count_against_the_base(self):
        m = mdl.Model()
        for p in ("f.md", "f.md.old.1", "f.md.old.2", "f.md.old.1.old.1"):
            m.see(p, FakeFile(p))
        self.assertEqual(m.display("f.md")[1], "Conflict (3 older copies)")

    def test_other_folders_do_not_mix(self):
        m = mdl.Model()
        m.see("a/f.md", FakeFile("1"))
        m.see("b/f.md.old.1", FakeFile("2"))
        self.assertEqual(m.display("a/f.md"), ((), ""))

    def test_forget_copy_updates_the_base(self):
        m = mdl.Model()
        for p in ("f.md", "f.md.old.1"):
            m.see(p, FakeFile(p))
        self.assertEqual(sorted(m.forget_copy("f.md.old.1")), ["f.md", "f.md.old.1"])
        self.assertEqual(m.display("f.md"), ((), ""))
        self.assertEqual(m.forget_copy("f.md"), [])


class CapsTest(unittest.TestCase):
    def test_states_cap_plus_one_evicts_the_least_recent(self):
        m = mdl.Model()
        for i in range(base.STATES_CAP):
            m.put("s%d" % i, (0, None, 0, None))
        m.get("s0")                    # recently used: survives
        m.put("extra", (0, None, 0, None))
        self.assertEqual(len(m.states), base.STATES_CAP)
        self.assertIn("s0", m.states)
        self.assertNotIn("s1", m.states)

    def test_live_cap_plus_one(self):
        m = mdl.Model()
        for i in range(base.LIVE_CAP + 1):
            m.see("l%d" % i, FakeFile("x"))
        self.assertEqual(len(m.live), base.LIVE_CAP)
        self.assertNotIn("l0", m.live)

    def test_copies_key_cap_plus_one(self):
        m = mdl.Model()
        for i in range(base.COPIES_CAP + 1):
            m.see("c%d.old.1" % i, FakeFile("x"))
        self.assertEqual(len(m.copies), base.COPIES_CAP)
        self.assertNotIn(("", "c0"), m.copies)

    def test_copies_per_key_cap_plus_one(self):
        m = mdl.Model()
        for i in range(1, base.COPIES_PER_KEY + 2):
            m.see("f.old.%d" % i, FakeFile("x"))
        self.assertEqual(len(m.copies[("", "f")]), base.COPIES_PER_KEY)

    def test_pin_selection_cap_plus_one(self):
        r = Rig()
        for n, want_sensitive in ((base.PIN_MAX_ITEMS, True), (base.PIN_MAX_ITEMS + 1, False)):
            files = []
            for i in range(n):
                r.state("p%d" % i)
                files.append(r.file("p%d" % i))
            first = r.logic.file_entries(files)[0]
            self.assertEqual(first[1], want_sensitive, n)
        self.assertEqual(first[0], "Keep offline (select at most 100 items)")

    def test_unpin_selection_cap_plus_one(self):
        r = Rig()
        files = []
        for i in range(base.PIN_MAX_ITEMS + 1):
            r.state("p%d" % i, pin="self")
            files.append(r.file("p%d" % i))
        self.assertEqual(r.logic.file_entries(files)[0][:2], ("Remove offline pin (select at most 100 items)", False))

    def test_label_cap(self):
        self.assertEqual(len(mdl.label_safe("n" * base.LABEL_MAX)), base.LABEL_MAX)
        self.assertEqual(len(mdl.label_safe("n" * (base.LABEL_MAX + 1))), base.LABEL_MAX)
        self.assertEqual(mdl.label_safe("my_file_name"), "my__file__name")


class UpdateFileInfoTest(unittest.TestCase):
    def test_out_of_scope_files_are_left_alone(self):
        r = Rig()
        home = os.path.expanduser("~")
        for name, f in (("nas local_root", FakeFile(home + "/gdrive/a")), ("sibling", FakeFile(MOUNT + "2/a")),
                        ("tmp", FakeFile("/tmp/x")), ("non file", FakeFile(MOUNT + "/a", "smb")),
                        ("test tree", FakeFile("/tmp/hd/HomeDrive/a"))):
            with self.subTest(name):
                r.logic.update_file_info(f)
                self.assertEqual((f.emblems, f.attrs), ([], {}))
        self.assertEqual(len(r.engine.queue), 0)
        self.assertEqual(len(r.model.live), 0)

    def test_miss_enqueues_once_and_answers_with_nothing(self):
        r = Rig()
        f = r.file("a.txt")
        r.logic.update_file_info(f)
        r.logic.update_file_info(f)
        self.assertEqual(list(r.engine.queue), ["a.txt"])
        self.assertEqual((f.emblems, f.attrs), ([], {}))

    def test_hit_sets_emblems_and_column(self):
        r = Rig()
        r.state("a.txt", pin="self", cache="full")
        f = r.file("a.txt")
        r.logic.update_file_info(f)
        self.assertEqual(f.emblems, ["homedrive-pinned"])
        self.assertEqual(f.attrs, {base.COLUMN: "Pinned"})
        self.assertEqual(len(r.engine.queue), 0)

    def test_resolved_alias_is_in_scope(self):
        r = Rig()
        r.state("a.txt", cache="full")
        f = r.file("a.txt", root=RESOLVED)
        r.logic.update_file_info(f)
        self.assertEqual(f.emblems, ["homedrive-cached"])

    def test_mount_root_entry_only_shows_offline(self):
        r = Rig("up")
        f = r.file("")
        r.logic.update_file_info(f)
        self.assertEqual((f.emblems, f.attrs), ([], {}))
        r.model.status = "down"
        f2 = r.file("")
        r.logic.update_file_info(f2)
        self.assertEqual((f2.emblems, f2.attrs), (["homedrive-offline"], {}))
        self.assertEqual(len(r.engine.queue), 0)

    def test_nothing_is_enqueued_while_down_or_unsupported(self):
        for status in ("down", "unsupported", "connecting", "none"):
            r = Rig(status)
            r.logic.update_file_info(r.file("a"))
            self.assertEqual(len(r.engine.queue), 0, status)

    def test_conflict_pair_invalidates_the_one_that_arrived_first(self):
        r = Rig()
        base_f, copy_f = r.file("f.md"), r.file("f.md.old.1")
        r.logic.update_file_info(base_f)
        r.logic.update_file_info(copy_f)
        r.pump()
        self.assertEqual(base_f.invalidated, 1)
        self.assertEqual(copy_f.emblems, ["homedrive-conflict"])
        base_f2 = r.file("f.md")           # Nautilus re-asks after the invalidation
        r.model.live["f.md"] = base_f2
        r.logic.update_file_info(base_f2)
        self.assertEqual(base_f2.emblems, ["homedrive-conflict"])
        self.assertEqual(base_f2.attrs[base.COLUMN], "Conflict (1 older copy)")
        r.pump()
        self.assertEqual(copy_f.invalidated, 0)    # no ping-pong

    def test_debug_logging_is_off_by_default(self):
        with mock.patch.object(base.LOG, "info") as info:
            r = Rig()
            r.logic.update_file_info(r.file("secret-name.txt"))
        info.assert_not_called()

    def test_debug_logging_logs_paths_when_enabled(self):
        with mock.patch.object(base, "DEBUG", True), mock.patch.object(base.LOG, "info") as info:
            r = Rig()
            r.logic.update_file_info(r.file("a.txt"))
        info.assert_called_once()
        self.assertIn("a.txt", info.call_args[0])

    def test_a_broken_file_object_is_out_of_scope(self):
        r = Rig()
        r.logic.update_file_info(object())      # no get_location: must not raise


if __name__ == "__main__":
    unittest.main()
