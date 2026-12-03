#!/usr/bin/env python3
import json
import queue
import time
import unittest
from unittest import mock

import support
from support import EngineCase, FakeFile, Harness
import hd_base as base
import hd_engine


class ChangesTest(EngineCase):
    def setUp(self):
        super().setUp()
        self.up()
        self.see("a", "b")
        for p in ("a", "b"):
            self.e.request(p)
        self.h.fetch()

    def push(self, **kw):
        reply = {"epoch": "e1", "seq": 12, "resync": False, "changes": []}
        reply.update(kw)
        self.agent.changes.append(reply)
        self.e.watch_step()
        self.h.pump()

    def test_item_record_refetches_a_live_path_and_advances_the_cursor(self):
        self.push(changes=[{"seq": 11, "path": "a", "kind": "item"}])
        self.assertEqual(self.e.since, 12)
        self.assertEqual(list(self.e.queue), ["a"])
        self.assertIn("a", self.m.states)     # the old state stays until the answer lands
        self.agent.items["a"] = {"path": "a", "cache": "full"}
        before = self.m.live["a"].invalidated
        self.h.fetch()
        self.assertEqual(self.m.display("a")[0], ("homedrive-cached",))
        self.assertEqual(self.m.live["a"].invalidated, before + 1)

    def test_item_record_for_a_path_not_shown_just_drops_its_state(self):
        self.m.put("far", (0, None, 0, None))
        self.push(changes=[{"seq": 11, "path": "far", "kind": "item"}])
        self.assertNotIn("far", self.m.states)
        self.assertEqual(len(self.e.queue), 0)

    def test_lost_update_reenqueues_once(self):
        self.e.request("a")
        self.assertIn("a", self.e.inflight)
        self.push(changes=[{"seq": 11, "path": "a", "kind": "item"}])
        self.assertEqual(self.e.dirty, {"a"})
        self.h.fetch()                           # the in-flight answer lands
        self.assertEqual(list(self.e.queue), ["a"])
        self.assertEqual(self.e.dirty, set())
        self.h.fetch()
        self.assertEqual(len(self.e.queue), 0)
        self.assertEqual(len(self.agent.calls("/v1/status")), 3)

    def test_subtree_record(self):
        self.see("dir/x", "dir2/y")
        self.m.put("dir/x", (0, None, 0, None))
        self.m.put("dir/gone", (0, None, 0, None))
        self.push(changes=[{"seq": 11, "path": "dir", "kind": "subtree"}])
        self.assertNotIn("dir/gone", self.m.states)      # not shown: dropped
        self.assertEqual(list(self.e.queue), ["dir/x"])  # shown: refetched, "dir2" untouched

    def test_cache_record_refetches_live_items_once_per_interval(self):
        now = [100.0]
        self.e.clock = lambda: now[0]
        self.push(changes=[{"seq": 11, "path": "", "kind": "cache"}])
        self.assertEqual(sorted(self.e.queue), ["a", "b"])
        self.e.queue.clear()
        self.e.inflight.clear()
        now[0] += base.RESYNC_MIN_INTERVAL - 1       # one second too early
        self.push(seq=13, changes=[{"seq": 13, "path": "", "kind": "cache"}])
        self.assertEqual(len(self.e.queue), 0)
        self.assertEqual(self.e.refetch_kind, "cache")
        now[0] += 1                                   # the interval has passed
        self.push(seq=14)
        self.assertEqual(sorted(self.e.queue), ["a", "b"])
        self.assertIsNone(self.e.refetch_kind)

    def test_resync_keeps_shown_states_until_answers_land_and_is_rate_limited(self):
        now = [100.0]
        self.e.clock = lambda: now[0]
        self.m.put("hidden", (0, None, 0, None))
        self.push(resync=True, seq=40)
        self.assertEqual(self.e.since, 40)
        self.assertNotIn("hidden", self.m.states)
        self.assertIn("a", self.m.states)
        self.assertEqual(sorted(self.e.queue), ["a", "b"])
        self.e.queue.clear()
        self.e.inflight.clear()
        now[0] += 3
        self.push(resync=True, seq=41)               # too soon: deferred, not dropped
        self.assertEqual(len(self.e.queue), 0)
        self.assertEqual(self.e.refetch_kind, "resync")
        now[0] += base.RESYNC_MIN_INTERVAL
        self.push(seq=42)
        self.assertEqual(sorted(self.e.queue), ["a", "b"])

    def test_resync_with_new_epoch_adopts_it_and_refreshes_the_mount(self):
        self.push(resync=True, epoch="e2", seq=5)
        self.assertEqual((self.e.epoch, self.e.since), ("e2", 5))
        self.assertTrue(self.e.mount_dirty)
        self.e.watch_step()
        self.assertIn("epoch=e2&since=5", self.agent.calls("/v1/changes")[-1][1])

    def test_mount_record_refreshes_the_mount_document(self):
        self.agent.mount = support.mount_doc(uploads={"queued": 9, "in_progress": 0, "retrying": 0})
        self.push(changes=[{"seq": 11, "path": "", "kind": "mount"}])
        self.h.fetch()
        self.assertEqual(self.m.mount["uploads"]["queued"], 9)

    def test_mount_refresh_reporting_api_v2_is_unsupported(self):
        self.agent.mount = support.mount_doc(api="v2")
        self.push(changes=[{"seq": 11, "path": "", "kind": "mount"}])
        self.h.fetch()
        self.assertEqual(self.m.status, "unsupported")

    def test_bad_records_are_ignored(self):
        self.push(changes=["x", {"kind": "item", "path": 3}, {"kind": "item", "path": "z" * 5000, "seq": 9},
                           {"kind": "weird", "path": "a", "seq": 8}])
        self.assertEqual(len(self.e.queue), 0)

    def test_watcher_error_backs_off_without_marking_down(self):
        waits = []
        self.e.stop_evt = mock.Mock(wait=lambda d=None: waits.append(d))
        self.e._wclient = mock.Mock(socket_path=self.e.socket_path,
                                    request=mock.Mock(side_effect=base.AgentError("timeout")))
        for _ in range(3):
            self.e.watch_step()
        self.assertEqual(waits, [1, 2, 4])
        self.assertEqual(self.m.status, "up")

    def test_response_from_an_old_connection_is_discarded(self):
        class Stale:
            socket_path = self.e.socket_path

            def request(s, *a, **kw):
                self.e.gen += 1
                return 200, {"epoch": "e1", "seq": 99, "resync": False, "changes": []}

        self.e._wclient = Stale()
        self.e.watch_step()
        self.assertEqual(self.e.since, 10)


if __name__ == "__main__":
    unittest.main()
