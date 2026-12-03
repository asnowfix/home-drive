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
        self.e.reconnect_evt = mock.Mock(wait=lambda d=None: waits.append(d))
        self.e._wclient = mock.Mock(socket_path=self.e.socket_path,
                                    request=mock.Mock(side_effect=base.AgentError("timeout")))
        for _ in range(3):
            self.e.watch_step()
        self.assertEqual(waits, [1, 2, 4])
        self.assertEqual(self.m.status, "up")
        self.assertTrue(self.e.mount_dirty)   # the status connection will probe /v1/mount

    def test_reconnect_resets_the_watcher_backoff_and_wakes_it(self):
        self.e._wfail = 5
        self.e.reconnect_evt.clear()
        self.e._go_down()
        self.h.pump()
        self.assertTrue(self.h.connect())
        self.assertEqual(self.e._wfail, 0)
        self.assertTrue(self.e.reconnect_evt.is_set())

    def test_agent_death_while_idle_is_noticed_through_the_watcher(self):
        self.e.watch_step()                  # opens the watcher connection
        self.e._wclient.close()
        self.e._sclient.close()
        self.agent.server.shutdown()
        self.agent.server.server_close()
        self.e.reconnect_evt = mock.Mock()
        self.e.watch_step()                  # fails: asks the status worker to probe
        self.assertTrue(self.e.mount_dirty)
        self.h.fetch()                       # GET /v1/mount is refused
        self.assertEqual(self.m.status, "down")
        self.assertEqual(self.m.root_emblems(), ("homedrive-offline",))


class MalformedReplyTest(EngineCase):
    def setUp(self):
        super().setUp()
        self.up()

    def changes(self, **kw):
        reply = {"epoch": "e1", "seq": None, "resync": False, "changes": []}
        reply.update(kw)
        self.agent.changes.append(reply)
        self.e.watch_step()
        self.h.pump()

    def test_bad_seq_and_changes_values_are_ignored(self):
        for name, kw in (("null seq", {"seq": None}), ("string seq", {"seq": "12"}),
                         ("bool seq", {"seq": True}), ("null changes", {"changes": None}),
                         ("dict changes", {"changes": {"a": 1}}),
                         ("string record seq", {"changes": [{"seq": "x", "path": "a", "kind": "item"}]}),
                         ("resync with bad seq", {"resync": True, "seq": "x", "changes": None})):
            with self.subTest(name):
                self.changes(**kw)
                self.assertIsInstance(self.e.since, int)
                self.assertEqual(self.e.since, 10)
        self.e.watch_step()                   # the next poll URL is still well formed
        self.assertIn("since=10&", self.agent.calls("/v1/changes")[-1][1])

    def test_null_features_and_drive(self):
        self.agent.mount = support.mount_doc(features=None, drive=None, cache=None)
        h = Harness(self.agent)
        self.addCleanup(h.close)
        self.assertTrue(h.connect())
        self.assertEqual(h.model.features, frozenset())
        self.assertEqual(h.model.root_emblems(), ())
        h.engine._apply_mount(support.mount_doc(features=None, drive=None))
        h.engine._action_done(["a"], {"pinned_bytes": 5})
        self.assertEqual(h.model.features, frozenset())
        self.assertEqual(h.model.mount["cache"]["pinned_bytes"], 5)

    def test_null_seq_in_the_mount_document_starts_the_cursor_at_zero(self):
        self.agent.mount = support.mount_doc(seq=None)
        h = Harness(self.agent)
        self.addCleanup(h.close)
        self.assertTrue(h.connect())
        self.assertEqual(h.engine.since, 0)

    def test_a_step_that_raises_does_not_end_its_worker(self):
        for name, step, loop in (("status", "status_step", "_status_loop"),
                                 ("watcher", "watch_step", "_watch_loop"),
                                 ("action", "action_step", "_action_loop")):
            with self.subTest(name):
                calls = []
                e = self.e
                e.connected = True
                e.stop_evt = mock.Mock(is_set=lambda: len(calls) >= 2, wait=lambda d=None: None)

                def boom():
                    calls.append(1)
                    raise ValueError("malformed")

                with mock.patch.object(e, step, boom), self.assertLogs(base.LOG, "ERROR"):
                    getattr(e, loop)()
                self.assertEqual(len(calls), 2)

    def test_plain_text_413_still_halves_the_batch(self):
        self.agent.max_paths = 2
        self.agent.plain_errors = True
        for i in range(4):
            self.e.request("f%d" % i)
        while self.e.queue:
            self.h.fetch()
        self.assertEqual(len(self.m.states), 4)
        self.assertEqual([len(r[2]["paths"]) for r in self.agent.calls("/v1/status")][:2], [4, 2])

    def test_non_json_bodies(self):
        cases = [("503 text", 503, b"unavailable", (503, None)), ("500 empty", 500, b"", (500, None))]
        for name, status, raw, want in cases:
            with self.subTest(name):
                client = base.AgentClient(self.agent.sock)
                self.addCleanup(client.close)
                with mock.patch.object(self.agent, "handle", lambda m, p, b: (status, raw.decode())):
                    self.assertEqual(client.request("GET", "/v1/mount"), want)
        client = base.AgentClient(self.agent.sock)
        self.addCleanup(client.close)
        with mock.patch.object(self.agent, "handle", lambda m, p, b: (200, "not json")):
            with self.assertRaises(base.AgentError) as cm:
                client.request("GET", "/v1/mount")
        self.assertEqual(cm.exception.kind, "bad")

    def test_a_503_mount_reply_is_connecting_not_down(self):
        with mock.patch.object(self.agent, "handle", lambda m, p, b: (503, "starting")):
            h = Harness(self.agent)
            self.addCleanup(h.close)
            self.assertFalse(h.connect())
        self.assertEqual(h.model.status, "connecting")

    def test_status_step_that_raises_releases_its_batch(self):
        self.e.request("a")
        with mock.patch.object(self.e, "_status_job", side_effect=ValueError("x")):
            with self.assertRaises(ValueError):
                self.e.status_step()
        self.h.pump()
        self.assertEqual(self.e.inflight, set())

    def test_reconnect_during_a_watcher_request_is_not_lost(self):
        def request(*a, **kw):
            self.e.reconnect_evt.set()       # a reconnect lands while the poll is in flight
            raise base.AgentError("timeout")

        self.e._wclient = mock.Mock(socket_path=self.e.socket_path, request=request)
        start = time.monotonic()
        self.e.watch_step()                  # the backoff wait (1 s) must return at once
        self.assertLess(time.monotonic() - start, 0.5)

    def test_paths_beyond_a_short_items_list_leave_dirty_and_inflight(self):
        self.e.request("a")
        self.e.request("b")
        self.e.dirty.add("b")
        self.e._apply_status(["a", "b"], [{"path": "a"}])
        self.assertEqual((self.e.inflight, self.e.dirty), (set(), set()))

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
