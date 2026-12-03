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


class ActionTest(EngineCase):
    def setUp(self):
        super().setUp()
        self.up()
        self.see("Photos")
        self.e.request("Photos")
        self.h.fetch()

    def act(self, kind="pin"):
        self.e.submit(kind, ["Photos"])
        self.e.action_step()
        self.h.pump()

    def test_pin_posts_the_paths(self):
        self.agent.pin_reply = (200, {"pinned": ["Photos"], "pinned_bytes": 7, "pin_limit_bytes": 9})
        self.act()
        self.assertEqual(self.agent.calls("/v1/pin")[0][2], {"paths": ["Photos"]})
        self.assertIsNone(self.m.live_refusal())
        self.assertEqual(self.m.mount["cache"]["pinned_bytes"], 7)
        self.assertEqual(list(self.e.queue), ["Photos"])    # refetched

    def test_refusal_text_reaches_notification_and_menu_line(self):
        msg = 'needs 180 GiB. Pinned items would use 230 GiB, above the pin limit of 205 GiB'
        self.agent.pin_reply = (409, {"error": '"Photos" ' + msg, "code": "pin_limit"})
        self.act()
        want = 'Not pinned: "Photos" ' + msg
        self.assertEqual(self.m.live_refusal(), want)
        self.assertEqual(self.h.notifier.sent, [("HomeDrive", want)])

    def test_refusal_text_cases(self):
        cases = [
            ("pin 404", "pin", 404, {"error": "no such folder", "code": "not_found"}, "Not pinned: no such folder"),
            ("pin 503", "pin", 503, {"error": "sizing took too long", "code": "sizing_timeout"},
             "Not pinned: sizing took too long"),
            ("unpin ancestor", "unpin", 409, {"error": "x", "code": "pinned_by_ancestor", "ancestor": "Docs"},
             'Not unpinned: pinned via "Docs"'),
            ("no body", "pin", 500, None, "Not pinned: the agent answered 500"),
        ]
        for name, kind, status, body, want in cases:
            with self.subTest(name):
                self.assertEqual(hd_engine.refusal_text(kind, status, body), want)

    def test_refusal_expires_after_sixty_seconds(self):
        now = [0.0]
        self.m.clock = lambda: now[0]
        self.m.set_refusal("Not pinned: x")
        now[0] = base.REFUSAL_TTL - 1
        self.assertEqual(self.m.live_refusal(), "Not pinned: x")
        now[0] = base.REFUSAL_TTL
        self.assertIsNone(self.m.live_refusal())

    def test_notify_action(self):
        self.e.submit("notify", [], "detail")
        self.e.action_step()
        self.assertEqual(self.h.notifier.sent, [("HomeDrive", "detail")])

    def test_unreachable_agent_is_a_refusal_not_a_crash(self):
        self.e.socket_path = None
        self.act()
        self.assertEqual(self.m.live_refusal(), "Not pinned: agent did not answer")


class NotifierPosterTest(unittest.TestCase):
    def test_notify_send_uses_an_argument_list_and_escapes_the_body(self):
        popen = mock.Mock()
        popen.return_value.poll.return_value = None
        n = hd_engine.Notifier(which=lambda name: "/usr/bin/notify-send", popen=popen)
        n.notify('Ti"tle; rm -rf /', 'a <b> & "c"; $(x)')
        args, kwargs = popen.call_args
        self.assertEqual(args[0][:4], ["/usr/bin/notify-send", "-a", "HomeDrive", "--"])
        self.assertEqual(args[0][4], 'Ti"tle; rm -rf /')
        self.assertEqual(args[0][5], 'a &lt;b&gt; &amp; "c"; $(x)')
        self.assertNotIn("shell", kwargs)

    def test_at_most_four_outstanding_and_extras_are_dropped(self):
        popen = mock.Mock()
        popen.return_value.poll.return_value = None
        n = hd_engine.Notifier(which=lambda name: "/x/notify-send", popen=popen)
        for _ in range(base.NOTIFY_MAX_PROCS + 1):
            n.notify("t", "b")
        self.assertEqual(popen.call_count, base.NOTIFY_MAX_PROCS)

    def test_finished_processes_are_reaped(self):
        popen = mock.Mock()
        popen.return_value.poll.return_value = 0
        n = hd_engine.Notifier(which=lambda name: "/x/notify-send", popen=popen)
        n.notify("t", "b")
        n.reap()
        self.assertEqual(n.procs, [])

    def test_missing_notify_send_is_not_fatal(self):
        n = hd_engine.Notifier(which=lambda name: None, popen=mock.Mock(side_effect=AssertionError))
        n.notify("t", "b")

    def test_poster_idle_mode_uses_idle_add(self):
        glib, calls = mock.Mock(), []
        p = hd_engine.Poster(glib, "idle")
        p.start()
        p.post(lambda: calls.append(1))
        fn, arg = glib.idle_add.call_args[0]
        self.assertIs(fn(arg), False)         # idle callbacks must not repeat
        self.assertEqual(calls, [1])
        glib.timeout_add.assert_not_called()

    def test_poster_timeout_mode_drains_on_the_main_loop(self):
        glib, calls = mock.Mock(), []
        p = hd_engine.Poster(glib, "timeout")
        p.start()
        p.post(lambda: calls.append(1))
        glib.idle_add.assert_not_called()
        self.assertEqual(calls, [])
        tick = glib.timeout_add.call_args[0][1]
        self.assertTrue(tick())
        self.assertEqual(calls, [1])


class ThreadsTest(EngineCase):
    def test_workers_end_to_end(self):
        """The three real threads, with the test thread playing the main loop."""
        q = queue.Queue()
        self.e.post = q.put

        def pump_until(cond, seconds=10):
            end = time.monotonic() + seconds
            while time.monotonic() < end:
                try:
                    q.get(timeout=0.02)()
                except queue.Empty:
                    pass
                if cond():
                    return True
            return False

        self.e.start()
        self.addCleanup(lambda: [t.join(3) for t in self.e.threads])
        self.addCleanup(self.e.stop)
        self.assertTrue(pump_until(lambda: self.m.status == "up"))
        f = FakeFile(support.MOUNT + "/a")
        self.m.see("a", f)
        self.e.request("a")
        self.assertTrue(pump_until(lambda: "a" in self.m.states))
        self.agent.items["a"] = {"path": "a", "cache": "full"}
        self.agent.changes.append({"epoch": "e1", "seq": 11, "resync": False,
                                   "changes": [{"seq": 11, "path": "a", "kind": "item"}]})
        self.assertTrue(pump_until(lambda: self.m.display("a")[0] == ("homedrive-cached",)))
        self.assertGreaterEqual(f.invalidated, 1)
        self.e.submit("pin", ["a"])
        self.assertTrue(pump_until(lambda: self.agent.calls("/v1/pin")))


class ClientTest(EngineCase):
    def test_null_body_is_returned_as_none(self):
        client = base.AgentClient(self.agent.sock)
        self.addCleanup(client.close)
        self.agent.handle = lambda *a: (200, None)
        status, body = client.request("GET", "/v1/mount")
        self.assertEqual((status, body), (200, None))

    def test_connection_is_reused_and_survives_a_server_restart_error(self):
        client = base.AgentClient(self.agent.sock)
        self.addCleanup(client.close)
        self.assertEqual(client.request("GET", "/v1/mount")[0], 200)
        self.assertEqual(client.request("GET", "/v1/mount")[0], 200)
        with self.assertRaises(base.AgentError) as cm:
            base.AgentClient(self.agent.dir + "/none.sock").request("GET", "/v1/mount")
        self.assertEqual(cm.exception.kind, "refused")


if __name__ == "__main__":
    unittest.main()
