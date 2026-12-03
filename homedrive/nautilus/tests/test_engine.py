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


class ConnectTest(EngineCase):
    def test_connect_takes_cursor_and_features_from_mount(self):
        self.agent.mount = support.mount_doc(epoch="abc", seq=77)
        self.up()
        self.assertEqual((self.e.epoch, self.e.since), ("abc", 77))
        self.assertIn("pin", self.m.features)
        self.assertEqual(self.e.mounts, (support.MOUNT, support.RESOLVED))

    def test_first_changes_request_starts_at_mount_seq(self):
        self.agent.mount = support.mount_doc(epoch="abc", seq=77)
        self.up()
        self.e.watch_step()
        (_, url, _), = self.agent.calls("/v1/changes")
        self.assertEqual(url, "/v1/changes?epoch=abc&since=77&wait=25")

    def test_unsupported_states(self):
        cases = [("mount doc api v2", {"mount": support.mount_doc(api="v2")}, {}),
                 ("discovery api v2", {}, {"api": "v2"})]
        for name, agent_kw, disc_kw in cases:
            with self.subTest(name):
                self.agent.mount = agent_kw.get("mount", support.mount_doc())
                self.agent.write_discovery(**disc_kw)
                self.h = Harness(self.agent)
                self.addCleanup(self.h.close)
                self.assertFalse(self.h.connect())
                self.assertEqual(self.h.model.status, "unsupported")
                self.assertFalse(self.h.engine.connected)

    def test_no_discovery_file_means_none(self):
        h = Harness(self.agent)
        h.engine.discover = lambda: base.load_discovery(self.agent.dir + "/missing")
        self.assertFalse(h.connect())
        self.assertEqual(h.model.status, "none")
        self.assertEqual(h.engine.mounts, ())

    def test_refused_connection_is_down(self):
        self.agent.write_discovery(socket=self.agent.dir + "/gone.sock")
        self.assertFalse(self.h.connect())
        self.assertEqual(self.m.status, "down")

    def test_reconnect_backoff_sequence(self):
        waits = []

        class Evt:
            def is_set(s):
                return len(waits) >= 7

            def wait(s, d=None):
                waits.append(d)

        self.e.stop_evt = Evt()
        self.e.connect_step = lambda: False
        self.e._status_loop()
        self.assertEqual(waits, [1, 2, 4, 8, 16, 30, 30])


class BatchTest(EngineCase):
    def sizes(self):
        return [len(r[2]["paths"]) for r in self.agent.calls("/v1/status")]

    def drain_all(self):
        while self.e.queue:
            self.h.fetch()

    def test_batch_by_count_at_cap_plus_one(self):
        self.up()
        for i in range(base.BATCH_PATHS + 1):
            self.e.request("f%04d" % i)
        self.drain_all()
        self.assertEqual(self.sizes(), [base.BATCH_PATHS, 1])
        self.assertEqual(len(self.m.states), base.BATCH_PATHS + 1)

    def test_batch_by_bytes(self):
        self.up()
        long_names = ["%04d" % i + "x" * 3990 for i in range(300)]   # ~1.2 MB of paths
        for p in long_names:
            self.e.request(p)
        self.drain_all()
        calls = self.agent.calls("/v1/status")
        self.assertGreater(len(calls), 1)
        received = [n for route, n in self.agent.sizes if route == "/v1/status"]
        self.assertEqual(len(received), len(calls))
        self.assertTrue(all(0 < n <= base.BATCH_BYTES for n in received), received)
        self.assertEqual(sum(self.sizes()), 300)

    def test_one_more_path_than_fits_goes_to_the_next_batch(self):
        self.up()
        per = len(json.dumps("p" * 4000).encode()) + 1
        fit = (base.BATCH_BYTES - len('{"paths":[]}')) // per
        for i in range(fit + 1):
            self.e.request(("%05d" % i).ljust(4000, "p"))
        self.drain_all()
        self.assertEqual(self.sizes(), [fit, 1])

    def test_413_halves_and_retries(self):
        self.up()
        self.agent.max_paths = 100
        for i in range(400):
            self.e.request("f%03d" % i)
        self.drain_all()
        self.assertEqual(self.sizes()[:3], [400, 200, 100])
        self.assertEqual(len(self.m.states), 400)
        self.assertEqual(self.e._max_batch, 100)   # stays halved for the connection

    def test_413_on_a_single_path_drops_it(self):
        self.up()
        self.agent.max_paths = 0
        self.e.request("only")
        self.h.fetch()
        self.assertNotIn("only", self.e.inflight)
        self.assertEqual(len(self.e.queue), 0)

    def test_queue_cap_drops_the_oldest_and_it_can_be_requested_again(self):
        self.up()
        for i in range(base.QUEUE_CAP + 1):
            self.e.request("q%05d" % i)
        self.assertEqual(len(self.e.queue), base.QUEUE_CAP)
        self.assertNotIn("q00000", self.e.inflight)
        self.assertEqual(len(self.e.inflight), base.QUEUE_CAP)
        self.e.request("q00000")
        self.assertIn("q00000", self.e.inflight)

    def test_requests_are_deduplicated_and_ignored_while_down(self):
        self.up()
        self.e.request("a")
        self.e.request("a")
        self.assertEqual(list(self.e.queue), ["a"])
        self.m.status = "down"
        self.e.request("b")
        self.assertEqual(list(self.e.queue), ["a"])


class AgentDownTest(EngineCase):
    def test_two_status_timeouts_in_a_row_mean_down(self):
        self.up()
        self.agent.status_delay = 2
        with mock.patch.object(base, "STATUS_TIMEOUT", 0.15):
            self.e.request("a")
            self.h.fetch()
            self.assertEqual(self.m.status, "up")
            self.assertEqual(list(self.e.queue), ["a"])
            self.h.fetch()
        self.assertEqual(self.m.status, "down")
        self.assertFalse(self.e.connected)
        self.assertEqual(len(self.e.queue), 0)

    def test_a_success_between_timeouts_resets_the_count(self):
        self.up()
        with mock.patch.object(base, "STATUS_TIMEOUT", 0.15):
            self.agent.status_delay = 2
            self.e.request("a")
            self.h.fetch()
            self.agent.status_delay = 0
            self.h.fetch()
            self.assertEqual(self.e._timeouts, 0)
            self.agent.status_delay = 2
            self.e.request("b")
            self.h.fetch()
        self.assertEqual(self.m.status, "up")

    def test_refused_connection_is_down_at_once(self):
        self.up()
        self.e._sclient.close()
        self.agent.server.shutdown()
        self.agent.server.server_close()
        self.e.request("a")
        self.h.fetch()
        self.assertEqual(self.m.status, "down")

    def test_pin_timeouts_never_mean_down(self):
        self.up()
        self.agent.pin_delay = 2
        with mock.patch.object(base, "ACTION_TIMEOUT", 0.15):
            for _ in range(3):
                self.e.submit("pin", ["a"])
                self.e.action_step()
                self.h.pump()
        self.assertEqual(self.m.status, "up")
        self.assertTrue(self.e.connected)
        self.assertEqual(self.e._timeouts, 0)
        self.assertEqual(self.m.live_refusal(), "Not pinned: agent did not answer")
        self.assertEqual(self.h.notifier.sent[-1][1], "Not pinned: agent did not answer")

    def test_down_clears_states_and_invalidates_live_files_in_chunks(self):
        self.up()
        files = {}
        for i in range(450):
            p = "d%03d" % i
            files[p] = FakeFile(support.MOUNT + "/" + p)
            self.m.see(p, files[p])
            self.m.put(p, (0, None, 0, None))
        self.e._go_down()
        self.assertEqual(len(self.h.posted), 1)
        before = sum(f.invalidated for f in files.values())
        self.h.posted.pop(0)()                 # first callback: the status change plus a chunk
        self.assertEqual(sum(f.invalidated for f in files.values()) - before, base.APPLY_PER_CALLBACK - 1)
        self.assertEqual(len(self.m.states), 0)
        callbacks = 1
        while self.h.posted:
            before = sum(f.invalidated for f in files.values())
            self.h.posted.pop(0)()
            callbacks += 1
            self.assertLessEqual(sum(f.invalidated for f in files.values()) - before,
                                 base.APPLY_PER_CALLBACK)
        self.assertEqual(sum(f.invalidated for f in files.values()), 450)
        self.assertEqual(callbacks, 3)

    def test_recovery_after_down_requests_live_files_again(self):
        self.up()
        self.see("a")
        self.e._go_down()
        self.h.pump()
        self.assertEqual(self.m.status, "down")
        self.assertTrue(self.h.connect())
        self.assertEqual(list(self.e.queue), ["a"])


if __name__ == "__main__":
    unittest.main()
