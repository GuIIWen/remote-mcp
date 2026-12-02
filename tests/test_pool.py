"""Unit tests for pool.py's connection-robustness logic (drop classification,
keepalive/heartbeat config, heartbeat, idle probe). No real SSH: connections
are fakes. Run from the repo root:  python -m unittest tests.test_pool -v"""
import asyncio
import contextlib
import io
import time
import unittest
from types import SimpleNamespace
from unittest import mock

import asyncssh

import pool


class FakeConn:
    def __init__(self, run_exc=None, run_delay=0.0):
        self.run_exc = run_exc
        self.run_delay = run_delay
        self.commands: list[str] = []
        self.closed = False

    async def run(self, cmd, check=False):
        self.commands.append(cmd)
        if self.run_delay:
            await asyncio.sleep(self.run_delay)
        if self.run_exc is not None:
            raise self.run_exc

    def close(self):
        self.closed = True


def register(conn, idle=0.0, idle_real=None):
    """Give a fake conn a stats entry, as _TrackedClient.connection_made does."""
    s = pool._ConnStats()
    now = time.monotonic()
    s.last_used = now - idle
    s.last_real = now - (idle if idle_real is None else idle_real)
    pool._conn_stats[conn] = s
    return s


def capture():
    return contextlib.redirect_stdout(io.StringIO())


class PoolTestCase(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self._saved = (pool.cfg, dict(pool._bastion_conns), dict(pool._target_conns), dict(pool._passwords))
        pool.cfg = {"bastion": {"host": "b", "user": "u", "port": 22}}
        pool._bastion_conns.clear()
        pool._target_conns.clear()
        pool._conn_stats.clear()
        pool._passwords.clear()
        pool._bastion_locks.clear()
        pool._auth_blocked.clear()
        pool._bastion_failed.clear()

    def tearDown(self):
        pool._auth_blocked.clear()
        pool._bastion_failed.clear()
        pool.cfg, bconns, targets, passwords = self._saved
        pool._bastion_conns.clear()
        pool._bastion_conns.update(bconns)
        pool._target_conns.clear()
        pool._target_conns.update(targets)
        pool._passwords.clear()
        pool._passwords.update(passwords)
        pool._conn_stats.clear()


class NodeRevisionTests(PoolTestCase):
    async def test_late_handshake_cannot_use_new_password_or_enter_cache(self):
        start, finish = asyncio.Event(), asyncio.Event()
        old, new = FakeConn(), FakeConn()
        pool.cfg = {"host": {"rev": {"via": "direct", "address": "old.invalid", "auth": "password"}}}

        async def connect(address, *, client_factory, **_kwargs):
            if address == "old.invalid":
                start.set()
                await finish.wait()
                client = client_factory()
                self.assertIsNone(client.password_auth_requested())
                self.assertIsNone(await client.kbdint_challenge_received("", "", "", [("password:", False)]))
                return old
            self.assertEqual(address, "new.invalid")
            self.assertEqual(client_factory().password_auth_requested(), "replacement")
            return new

        with mock.patch.object(asyncssh, "connect", side_effect=connect):
            stale = asyncio.create_task(pool.get_target("rev"))
            await asyncio.wait_for(start.wait(), 2)
            pool.apply_config({"host": {"rev": {
                "via": "direct", "address": "new.invalid", "auth": "password", "password": "replacement",
            }}})
            finish.set()
            with self.assertRaisesRegex(pool.NodeAccessDenied, "configuration changed"):
                await stale
            self.assertTrue(old.closed)
            self.assertNotIn("rev", pool._target_conns)
            self.assertIs(await pool.get_target("rev"), new)

    async def test_queued_exec_rechecks_permission_and_node_identity(self):
        for route, change in (
            ("direct", "read_only"), ("bastion", "replace"), ("hop", "revoke"), ("hop", "unrelated"),
        ):
            with self.subTest(route=route, change=change):
                start, finish = asyncio.Event(), asyncio.Event()

                @contextlib.asynccontextmanager
                async def wait_for_slot():
                    start.set()
                    await finish.wait()
                    yield

                cfg = {**pool.cfg, "hosts": {"allowed": ["queued"]}, "host": {
                    "queued": {"via": route, "address": "server.invalid"},
                    "unrelated": {"via": "direct", "address": "spare.invalid"},
                }}
                pool.cfg = cfg
                conn = FakeConn()
                conn.create_process = mock.AsyncMock(
                    return_value=SimpleNamespace(wait=mock.AsyncMock(return_value=SimpleNamespace(returncode=0)))
                )

                async def exec_queued():
                    with pool.node_request("queued", write=True):
                        return await pool.run("queued", "true")

                with mock.patch.object(pool, "get_target", return_value=conn), \
                        mock.patch.object(pool, "_ensure_bastion", return_value=conn), \
                        mock.patch.object(pool, "_hop_sem", side_effect=lambda _name: wait_for_slot()), \
                        mock.patch.object(pool, "_sems", {"queued": wait_for_slot()}):
                    request = asyncio.create_task(exec_queued())
                    await asyncio.wait_for(start.wait(), 2)
                    hosts = cfg["host"]
                    if change == "read_only":
                        pool.apply_config({**cfg, "host": {**hosts, "queued": {**hosts["queued"], "access": "read_only"}}})
                    elif change == "replace":
                        pool.apply_config({**cfg, "host": {"unrelated": hosts["unrelated"]}})
                        pool.apply_config(cfg)  # An identical replacement alias still has a new revision.
                    elif change == "revoke":
                        pool.apply_config({**cfg, "hosts": {"allowed": ["unrelated"]}})
                    else:
                        pool.apply_config({**cfg, "host": {**hosts, "unrelated": {
                            "via": "direct", "address": "spare-new.invalid",
                        }}})
                    finish.set()
                    if change == "unrelated":
                        self.assertEqual((await request).returncode, 0)
                        conn.create_process.assert_awaited_once()
                    else:
                        with self.assertRaises(pool.NodeAccessDenied):
                            await request
                        conn.create_process.assert_not_awaited()

    async def test_missing_exit_status_is_unknown_but_explicit_results_are_retained(self):
        for returncode in (None, 0, 2, -15, 124, 137):
            with self.subTest(returncode=returncode):
                result = SimpleNamespace(returncode=returncode, stdout="started")
                process = SimpleNamespace(wait=mock.AsyncMock(return_value=result))
                conn = FakeConn()
                conn.create_process = mock.AsyncMock(return_value=process)
                with mock.patch.object(pool, "get_target", return_value=conn):
                    if returncode is None:
                        with self.assertRaisesRegex(pool.RemoteResultUnknown, "without an exit status"):
                            await pool.run("command", "true")
                    else:
                        self.assertIs(await pool.run("command", "true"), result)
                conn.create_process.assert_awaited_once()


class AllowlistTests(PoolTestCase):
    def test_empty_rules_deny_all_and_reload_updates_the_revision(self):
        pool.cfg = {"host": {"sample": {"via": "direct", "address": "sample.invalid"}}}
        self.assertTrue(pool._allowed("sample"))
        previous_revision = pool.check_node_request("sample")
        result = pool.apply_config({**pool.cfg, "hosts": {"allowed": []}})
        self.assertTrue(result["allowed_changed"])
        self.assertFalse(pool._allowed("sample"))
        self.assertTrue(pool.apply_config({"host": pool.cfg["host"]})["allowed_changed"])
        self.assertNotEqual(pool.check_node_request("sample"), previous_revision)

    def test_invalid_rules_do_not_pass_validation(self):
        for allowed in ("sample", [1], {"sample": True}):
            with self.subTest(allowed=allowed):
                errors, _ = pool.validate_config({"hosts": {"allowed": allowed}})
                self.assertTrue(any("allowed" in error for error in errors))


class CommandResultTests(PoolTestCase):
    async def test_hop_keeps_ambiguous_exit_codes(self):
        pool.cfg["host"] = {"sample": {"via": "hop"}}
        conn = FakeConn()
        for code in (124, 137):
            with self.subTest(code=code):
                result = SimpleNamespace(returncode=code)
                process = SimpleNamespace(wait=mock.AsyncMock(return_value=result))
                conn.create_process = mock.AsyncMock(return_value=process)
                with mock.patch.object(pool, "_ensure_bastion", return_value=conn):
                    self.assertIs(await pool.run("sample", "true"), result)
                conn.create_process.assert_awaited_once()

    async def test_expired_local_wait_still_reports_timeout(self):
        process = SimpleNamespace(wait=mock.AsyncMock(side_effect=TimeoutError))
        conn = FakeConn()
        conn.create_process = mock.AsyncMock(return_value=process)
        with mock.patch.object(pool, "_kill_process", new_callable=mock.AsyncMock) as kill:
            with self.assertRaises(pool.RemoteTimeout):
                await pool._wait_for_process(conn, "true", 1, None)
        kill.assert_awaited_once_with(process)


class ClassifyDropTests(unittest.TestCase):
    def hints(self, *a, **kw):
        return " | ".join(pool.classify_drop(*a, **kw))

    def test_local_close_is_not_a_remote_drop(self):
        h = pool.classify_drop(None, 3600, 5, local=True)
        self.assertEqual(len(h), 1)
        self.assertIn("closed by this daemon", h[0])

    def test_exc_none_is_peer_clean_disconnect(self):
        self.assertIn("exc=None", self.hints(None, 1234, 1234))

    def test_keepalive_failure(self):
        exc = asyncssh.ConnectionLost("Server not responding to keepalive")
        h = self.hints(exc, 1234, 40)
        self.assertIn("keepalive failure", h)
        self.assertNotIn("exc=None", h)

    def test_plain_connection_lost_vs_disconnect_error(self):
        self.assertIn("without a DISCONNECT", self.hints(asyncssh.ConnectionLost("Connection lost"), 777, 7))
        self.assertIn("error code", self.hints(asyncssh.DisconnectError(2, "protocol error"), 777, 7))

    def test_oserror(self):
        self.assertIn("OS-level", self.hints(ConnectionResetError("reset"), 777, 7))

    def test_fixed_lifetime_detected(self):
        h = self.hints(None, 3600 + 12, 30)
        self.assertIn("fixed session lifetime", h)
        self.assertIn("1h00m00s", h)

    def test_idle_timeout_detected_and_heartbeat_note(self):
        h = self.hints(None, 5000, 1805)
        self.assertIn("idle-timeout policy", h)
        self.assertNotIn("not counting heartbeat", h)
        # last real call ~30m ago, but heartbeat touched the channel 20s ago
        h = self.hints(None, 5000, 20, idle_real=1805)
        self.assertIn("idle-timeout policy", h)
        self.assertIn("not counting heartbeat", h)

    def test_non_round_numbers_give_no_timing_hint(self):
        h = self.hints(None, 3600 + 500, 777)
        self.assertNotIn("round number", h)

    def test_near_round(self):
        self.assertEqual(pool._near_round(300), "5m00s")
        self.assertEqual(pool._near_round(28800 - 100), "8h00m00s")
        self.assertIsNone(pool._near_round(30))
        self.assertIsNone(pool._near_round(400))

    def test_fmt(self):
        self.assertEqual(pool._fmt_dur(5), "5s")
        self.assertEqual(pool._fmt_dur(125), "2m05s")
        self.assertEqual(pool._fmt_dur(3725), "1h02m05s")
        self.assertEqual(pool._fmt_exc(None), "clean close (exc=None)")
        self.assertIn("DisconnectError(code=11): bye", pool._fmt_exc(asyncssh.DisconnectError(11, "bye")))


class ConfigTests(PoolTestCase):
    def test_defaults(self):
        self.assertEqual(
            pool._keepalive_kwargs(), dict(keepalive_interval=15, keepalive_count_max=8)
        )
        self.assertEqual(pool._heartbeat_interval(), 60)

    def test_overrides(self):
        pool.cfg = {
            "bastion": {"keepalive_interval": 5, "keepalive_count_max": 2},
            "daemon": {"heartbeat_interval": 0},
        }
        self.assertEqual(
            pool._keepalive_kwargs(), dict(keepalive_interval=5, keepalive_count_max=2)
        )
        self.assertEqual(pool._heartbeat_interval(), 0)

    def test_tcp_keepalive_not_duplicated(self):
        self.assertNotIn("tcp_keepalive", pool._keepalive_kwargs())

    def test_validate_accepts_good_and_absent(self):
        self.assertEqual(pool.validate_config({}), ([], []))
        good = {
            "bastion": {"keepalive_interval": 0, "keepalive_count_max": 3},
            "daemon": {"heartbeat_interval": 0.5},
        }
        self.assertEqual(pool.validate_config(good)[0], [])

    def test_validate_rejects_bad(self):
        for sec, key, val in (
            ("bastion", "keepalive_interval", "15"),
            ("bastion", "keepalive_interval", -1),
            ("bastion", "keepalive_count_max", 0),
            ("bastion", "keepalive_count_max", 2.5),
            ("daemon", "heartbeat_interval", True),
            ("daemon", "heartbeat_interval", -5),
        ):
            errors, _ = pool.validate_config({sec: {key: val}})
            self.assertEqual(len(errors), 1, (sec, key, val))
            self.assertIn(key, errors[0])

    def test_apply_config_keeps_restart_only_sections(self):
        pool.cfg = {"bastion": {"host": "b", "user": "u", "port": 22}, "daemon": {"heartbeat_interval": 60}}
        new = {"bastion": {"host": "b", "user": "u", "port": 22, "keepalive_interval": 1},
               "daemon": {"heartbeat_interval": 1}}
        s = pool.apply_config(new)
        self.assertEqual(sorted(s["restart"]), ["bastion", "daemon"])
        self.assertEqual(pool._heartbeat_interval(), 60)
        self.assertEqual(pool._keepalive_kwargs()["keepalive_interval"], 15)


class HeartbeatTests(PoolTestCase):
    async def test_no_bastion_skips_and_never_reconnects(self):
        with mock.patch.object(pool, "_connect_bastion", side_effect=AssertionError("reconnect!")) as c, \
                mock.patch.object(pool, "_ensure_bastion", side_effect=AssertionError("reconnect!")) as e:
            self.assertIsNone(await pool.heartbeat_once())
            c.assert_not_called()
            e.assert_not_called()

    async def test_success_opens_channel_and_touches(self):
        conn = FakeConn()
        s = register(conn, idle=50, idle_real=50)
        pool._bastion_conns["default"] = conn
        self.assertTrue(await pool.heartbeat_once())
        self.assertEqual(conn.commands, ["true"])
        self.assertLess(time.monotonic() - s.last_used, 1)  # channel activity recorded
        self.assertGreater(time.monotonic() - s.last_real, 40)  # not a real call

    async def test_failure_is_logged_not_raised_and_keeps_conn(self):
        conn = FakeConn(run_exc=asyncssh.ConnectionLost("boom"))
        pool._bastion_conns["default"] = conn
        with capture() as out:
            self.assertFalse(await pool.heartbeat_once())
        self.assertIn("heartbeat failed", out.getvalue())
        self.assertIn("ConnectionLost", out.getvalue())
        self.assertIs(pool._bastion_conns.get("default"), conn)  # no invalidate -> no surprise TOTP
        self.assertFalse(conn.closed)

    async def test_timeout_is_failure(self):
        conn = FakeConn(run_delay=5)
        pool._bastion_conns["default"] = conn
        with mock.patch.object(pool, "HEARTBEAT_TIMEOUT", 0.05), capture() as out:
            self.assertFalse(await pool.heartbeat_once())
        self.assertIn("heartbeat failed", out.getvalue())

    async def test_does_not_take_bastion_lock(self):
        conn = FakeConn()
        pool._bastion_conns["default"] = conn
        async with pool._bastion_lock("default"):  # a real call holding the lock (e.g. mid-login)
            self.assertTrue(await asyncio.wait_for(pool.heartbeat_once(), 1))

    async def test_loop_disabled_returns_immediately(self):
        await asyncio.wait_for(pool.heartbeat_loop(0), 1)

    async def test_loop_beats_and_cancels_cleanly(self):
        conn = FakeConn()
        pool._bastion_conns["default"] = conn
        with capture():
            task = asyncio.create_task(pool.heartbeat_loop(0.02))
            await asyncio.sleep(0.15)
            task.cancel()
            with self.assertRaises(asyncio.CancelledError):
                await task
        self.assertGreaterEqual(len(conn.commands), 2)

    async def test_loop_survives_errors_and_no_bastion(self):
        with capture() as out, mock.patch.object(
            pool, "heartbeat_once", side_effect=[RuntimeError("x"), None, True]
        ) as hb:
            task = asyncio.create_task(pool.heartbeat_loop(0.01))
            await asyncio.sleep(0.15)
            task.cancel()
            with contextlib.suppress(asyncio.CancelledError):
                await task
        self.assertIn("heartbeat error", out.getvalue())
        self.assertGreaterEqual(hb.call_count, 3)


class IdleProbeTests(PoolTestCase):
    async def test_recent_use_skips_probe(self):
        conn = FakeConn()
        register(conn, idle=5)
        self.assertTrue(await pool._idle_probe_ok(conn, "bastion"))
        self.assertEqual(conn.commands, [])

    async def test_long_idle_probes_and_touches(self):
        conn = FakeConn()
        s = register(conn, idle=pool._PROBE_IDLE_AFTER + 30)
        self.assertTrue(await pool._idle_probe_ok(conn, "bastion"))
        self.assertEqual(conn.commands, ["true"])
        self.assertLess(time.monotonic() - s.last_used, 1)

    async def test_failed_probe_reports_dead(self):
        conn = FakeConn(run_exc=asyncssh.ConnectionLost("dead"))
        register(conn, idle=1000)
        with capture() as out:
            self.assertFalse(await pool._idle_probe_ok(conn, "bastion"))
        self.assertIn("liveness probe", out.getvalue())

    async def test_hung_probe_times_out(self):
        conn = FakeConn(run_delay=5)
        register(conn, idle=1000)
        with mock.patch.object(pool, "_PROBE_TIMEOUT", 0.05), capture():
            self.assertFalse(await pool._idle_probe_ok(conn, "bastion"))

    async def test_channel_open_refused_means_alive(self):
        # e.g. MaxSessions full: the server answered, so don't force a re-login
        conn = FakeConn(run_exc=asyncssh.ChannelOpenError(2, "administratively prohibited"))
        register(conn, idle=1000)
        self.assertTrue(await pool._idle_probe_ok(conn, "bastion"))

    async def test_unknown_conn_is_left_alone(self):
        conn = FakeConn()
        self.assertTrue(await pool._idle_probe_ok(conn, "bastion"))
        self.assertEqual(conn.commands, [])

    async def test_dead_bastion_reconnects_exactly_once(self):
        dead, fresh = FakeConn(run_exc=asyncssh.ConnectionLost("dead")), FakeConn()
        register(dead, idle=1000)
        pool._bastion_conns["default"] = dead
        with capture(), mock.patch.object(pool, "_connect_bastion", return_value=fresh) as c:
            got = await pool._ensure_bastion()
        self.assertIs(got, fresh)
        self.assertIs(pool._bastion_conns.get("default"), fresh)
        self.assertTrue(dead.closed)
        c.assert_called_once()

    async def test_healthy_bastion_not_reconnected(self):
        ok = FakeConn()
        register(ok, idle=1000)
        pool._bastion_conns["default"] = ok
        with mock.patch.object(pool, "_connect_bastion", side_effect=AssertionError("reconnect!")):
            self.assertIs(await pool._ensure_bastion(), ok)

    async def test_reconnect_errors_still_propagate_unchanged(self):
        # run()'s no-retry handling for PermissionDenied/TimeoutError relies on
        # these escaping _ensure_bastion as-is, not swallowed by the probe.
        for exc in (asyncssh.PermissionDenied("bad code"), TimeoutError("connect")):
            dead = FakeConn(run_exc=asyncssh.ConnectionLost("dead"))
            register(dead, idle=1000)
            pool._bastion_conns["default"] = dead
            with capture(), mock.patch.object(pool, "_connect_bastion", side_effect=exc) as c:
                with self.assertRaises(type(exc)):
                    await pool._ensure_bastion()
            c.assert_called_once()

    async def test_run_hop_no_retry_on_permission_denied(self):
        pool.cfg = {"bastion": {"host": "b", "user": "u", "port": 22},
                    "host": {"n1": {"via": "hop"}}}
        calls = []

        async def fake_hop(*a):
            calls.append(a)
            raise asyncssh.PermissionDenied("nope")

        with mock.patch.object(pool, "_run_hop", fake_hop):
            with self.assertRaises(asyncssh.PermissionDenied):
                await pool.run("n1", "echo")
        self.assertEqual(len(calls), 1)


class TrackingTests(PoolTestCase):
    async def test_in_use_touches_on_entry_and_exit(self):
        conn = FakeConn()
        s = register(conn, idle=100)
        with pool._in_use(conn, None):  # None (no bastion) is tolerated
            self.assertLess(time.monotonic() - s.last_real, 1)
            s.last_used = s.last_real = time.monotonic() - 50  # time passes mid-command
        self.assertLess(time.monotonic() - s.last_real, 1)

    async def test_in_use_host_includes_bastion_unless_direct(self):
        t, b = FakeConn(), FakeConn()
        st, sb = register(t, idle=100), register(b, idle=100)
        pool._bastion_conns["default"] = b
        pool.cfg = {"bastion": {"host": "b", "user": "u"}, "host": {"viab": {}, "d": {"via": "direct"}}}
        with pool._in_use_host("d", t):
            pass
        self.assertGreater(time.monotonic() - sb.last_used, 90)
        with pool._in_use_host("viab", t):
            pass
        self.assertLess(time.monotonic() - sb.last_used, 1)
        self.assertLess(time.monotonic() - st.last_used, 1)

    async def test_target_drop_logs_context(self):
        conn = FakeConn()
        client = pool._TargetClient("lab3")
        client.connection_made(conn)
        client._stats.connected_at -= 3600
        client._stats.last_used -= 3600
        client._stats.last_real -= 3600
        pool._target_conns["lab3"] = conn
        with capture() as out:
            client.connection_lost(None)
        text = out.getvalue()
        self.assertIn("[target lab3] connection lost: clean close", text)
        self.assertIn("alive 1h00m", text)
        self.assertIn("hint:", text)
        self.assertNotIn("lab3", pool._target_conns)
        self.assertNotIn(conn, pool._conn_stats)

    async def test_bastion_drop_announces_totp_only_when_current(self):
        conn = FakeConn()
        client = pool._BastionClient()
        client.connection_made(conn)
        pool._bastion_conns["default"] = conn
        with capture() as out:
            client.connection_lost(asyncssh.ConnectionLost("Connection lost"))
        self.assertIn("verification code", out.getvalue())
        self.assertIsNone(pool._bastion_conns.get("default"))

        # a stale client's late callback must not claim anything about the pool
        stale, newer = _bc(), FakeConn()
        pool._bastion_conns["default"] = newer
        with capture() as out:
            stale.connection_lost(None)
        self.assertNotIn("verification code", out.getvalue())
        self.assertIs(pool._bastion_conns.get("default"), newer)

    async def test_local_close_is_reported_as_local(self):
        conn = FakeConn()
        client = pool._BastionClient()
        client.connection_made(conn)
        pool._bastion_conns["default"] = conn
        pool._invalidate_bastion()
        self.assertTrue(conn.closed)
        with capture() as out:
            client.connection_lost(None)  # what asyncssh calls after our close()
        self.assertIn("closed by this daemon", out.getvalue())
        self.assertNotIn("exc=None: peer", out.getvalue())

    async def test_auth_completed_resets_age(self):
        client = pool._BastionClient()
        client.connection_made(FakeConn())
        client._stats.connected_at -= 600  # e.g. a slow TOTP prompt
        client.auth_completed()
        self.assertLess(time.monotonic() - client._stats.connected_at, 1)


def _bc():
    c = pool._BastionClient()
    c.connection_made(FakeConn())
    return c


class BastionPasswordTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self._saved = dict(pool._passwords)
        pool._passwords.clear()

    def tearDown(self):
        pool._passwords.clear()
        pool._passwords.update(self._saved)

    async def answer(self, client, prompts, typed=()):
        typed = iter(typed)
        asked: list[str] = []

        def fake_input(prompt):
            asked.append(prompt)
            return next(typed)

        with mock.patch("builtins.input", fake_input), \
                mock.patch.object(pool.getpass, "getpass", fake_input), capture():
            resp = await client.kbdint_challenge_received("", "", "", prompts)
        return resp, asked

    def test_prompt_classification(self):
        for p in ("Password: ", "password for huangqd:", "请输入密码：", "Passwd:", "登录口令："):
            self.assertTrue(pool.is_password_prompt(p), p)
        for p in ("Verification code: ", "One-time password: ", "OTP password:",
                  "请输入验证码：", "动态密码：", "动态口令：", "Token: ", "Passcode: "):
            self.assertFalse(pool.is_password_prompt(p), p)

    async def test_code_then_password_in_one_challenge(self):
        pool._passwords[pool.BASTION_PASSWORD_KEY] = "s3cret"
        resp, asked = await self.answer(
            _bc(), [("Verification code: ", False), ("Password: ", False)], ["123456"]
        )
        self.assertEqual(resp, ["123456", "s3cret"])
        self.assertEqual(asked, ["Verification code: "])

    async def test_code_then_password_across_challenges(self):
        pool._passwords[pool.BASTION_PASSWORD_KEY] = "s3cret"
        c = _bc()
        resp, asked = await self.answer(c, [("Verification code: ", True)], ["123456"])
        self.assertEqual(resp, ["123456"])
        resp, asked = await self.answer(c, [("Password: ", False)])
        self.assertEqual((resp, asked), (["s3cret"], []))

    async def test_password_sent_only_once_per_connection(self):
        pool._passwords[pool.BASTION_PASSWORD_KEY] = "wrong"
        c = _bc()
        await self.answer(c, [("Password: ", False)])
        # Falling through to AsyncSSH's ordinary password method must not
        # send the same configured password a second time.
        self.assertIsNone(c.password_auth_requested())
        resp, asked = await self.answer(c, [("Password: ", False)], ["typed"])
        self.assertEqual((resp, asked), (["typed"], ["Password: "]))
        # a fresh connection (reconnect) gets to try the saved one again
        resp, asked = await self.answer(_bc(), [("Password: ", False)])
        self.assertEqual((resp, asked), (["wrong"], []))

    async def test_plain_password_auth_shares_send_once_state(self):
        pool._passwords[pool.BASTION_PASSWORD_KEY] = "s3cret"
        c = _bc()
        self.assertEqual(c.password_auth_requested(), "s3cret")
        self.assertIsNone(c.password_auth_requested())
        resp, asked = await self.answer(c, [("Password: ", False)], ["typed"])
        self.assertEqual((resp, asked), (["typed"], ["Password: "]))

    async def test_no_saved_password_prompts_as_before(self):
        resp, asked = await self.answer(_bc(), [("Password: ", False)], ["typed"])
        self.assertEqual((resp, asked), (["typed"], ["Password: "]))

    def test_validate_bastion_fields(self):
        errors, warnings = pool.validate_config({"bastion": {"password": "x"}})
        self.assertEqual((errors, warnings), ([], []))
        errors, _ = pool.validate_config({"bastion": {"password": 123}})
        self.assertTrue(any("password" in e for e in errors))
        self.assertEqual(pool.validate_config({"bastion": {"auth": "password"}}), ([], []))
        errors, _ = pool.validate_config({"bastion": {"auth": "nope"}})
        self.assertTrue(any("auth" in e for e in errors))
        errors, _ = pool.validate_config({"bastion": {"key": "password"}})
        self.assertTrue(any("key" in e for e in errors))
        errors, _ = pool.validate_config({"bastion": {"key": __file__}})
        self.assertEqual(errors, [])
def _direct_pw(**kw) -> dict:
    hc = {"via": "direct", "address": "10.0.0.4", "port": 22, "user": "u", "auth": "password"}
    hc.update(kw)
    return hc


class PasswordTests(PoolTestCase):
    """Direct+password nodes: password reaches asyncssh, is never retried,
    and survives / is dropped across reload_config (apply_config) correctly."""

    async def test_connect_uses_password_and_offers_no_keys(self):
        pool.cfg = {"host": {"lab4": _direct_pw()}}
        pool._passwords["lab4"] = "s3cret"
        with mock.patch.object(pool.asyncssh, "connect", mock.AsyncMock(return_value=FakeConn())) as c:
            await pool.get_target("lab4")
        kwargs = c.await_args.kwargs
        self.assertEqual(c.await_args.args, ("10.0.0.4",))
        # the password is answered by the client callback, not passed as an argument
        self.assertIsNone(kwargs.get("password"))
        self.assertEqual(kwargs["client_factory"]().password_auth_requested(), "s3cret")
        self.assertIsNone(kwargs["client_keys"])  # rejected keys would count toward lockout
        self.assertIsNone(kwargs["agent_path"])
        self.assertNotIn("tunnel", kwargs)

    async def test_reconnect_reuses_password_silently(self):
        pool.cfg = {"host": {"lab4": _direct_pw()}}
        pool._passwords["lab4"] = "s3cret"
        with mock.patch.object(pool.asyncssh, "connect", mock.AsyncMock(return_value=FakeConn())) as c:
            await pool.get_target("lab4")
            pool._invalidate_target("lab4")
            await pool.get_target("lab4")
        self.assertEqual(
            [k.kwargs["client_factory"]().password_auth_requested() for k in c.await_args_list],
            ["s3cret", "s3cret"])

    async def test_run_does_not_retry_permission_denied(self):
        pool.cfg = {"host": {"lab4": _direct_pw()}}
        with mock.patch.object(pool, "get_target", mock.AsyncMock(
                side_effect=asyncssh.PermissionDenied("denied"))) as g:
            with self.assertRaises(asyncssh.PermissionDenied):
                await pool.run("lab4", "true")
        self.assertEqual(g.await_count, 1)

    def test_reload_adds_node_with_config_password(self):
        pool.cfg = {"host": {}}
        s = pool.apply_config({"host": {"lab4": _direct_pw(password="s3cret")}})
        self.assertEqual(s["added"], ["lab4"])
        self.assertEqual(s["need_password"], [])
        self.assertEqual(pool._passwords["lab4"], "s3cret")

    def test_reload_adds_node_without_password_needs_restart(self):
        pool.cfg = {"host": {}}
        s = pool.apply_config({"host": {"lab4": _direct_pw()}})
        self.assertEqual(s["need_password"], ["lab4"])
        self.assertNotIn("lab4", pool._passwords)

    def test_reload_keeps_typed_password_when_login_unchanged(self):
        pool.cfg = {"host": {"lab4": _direct_pw(default_cwd="/a")}}
        pool._passwords["lab4"] = "typed"
        s = pool.apply_config({"host": {"lab4": _direct_pw(default_cwd="/b")}})
        self.assertEqual(s["changed"], ["lab4"])
        self.assertEqual(s["need_password"], [])
        self.assertEqual(pool._passwords["lab4"], "typed")

    def test_reload_drops_typed_password_when_login_changed(self):
        for field, value in (("address", "10.0.0.99"), ("user", "other"), ("port", 2222)):
            pool.cfg = {"host": {"lab4": _direct_pw()}}
            pool._passwords["lab4"] = "typed"
            s = pool.apply_config({"host": {"lab4": _direct_pw(**{field: value})}})
            self.assertEqual(s["need_password"], ["lab4"], field)
            self.assertNotIn("lab4", pool._passwords, field)

    def test_reload_config_password_overrides_typed(self):
        pool.cfg = {"host": {"lab4": _direct_pw()}}
        pool._passwords["lab4"] = "typed"
        pool.apply_config({"host": {"lab4": _direct_pw(password="fromfile")}})
        self.assertEqual(pool._passwords["lab4"], "fromfile")

    def test_reload_drops_password_on_remove_or_switch_to_key(self):
        pool.cfg = {"host": {"lab4": _direct_pw(), "lab5": _direct_pw(address="10.0.0.5")}}
        pool._passwords.update({"lab4": "p4", "lab5": "p5"})
        conn = FakeConn()
        pool._target_conns["lab4"] = conn
        s = pool.apply_config({"host": {"lab5": _direct_pw(address="10.0.0.5", auth="key")}})
        self.assertEqual(s["removed"], ["lab4"])
        self.assertEqual(pool._passwords, {})
        self.assertTrue(conn.closed)
        self.assertNotIn("lab4", pool._target_conns)

    def test_validate_warns_password_on_non_direct(self):
        _, warnings = pool.validate_config({
            "bastion": {"host": "b"},
            "host": {"dev1": {"password": "x"}, "n1": {"via": "hop", "password": "x"}},
        })
        self.assertEqual(len(warnings), 2)
        for w in warnings:
            self.assertIn("password", w)
            self.assertNotIn("'x'", w)


class MultiBastionTests(PoolTestCase):
    def setUp(self):
        super().setUp()
        pool.cfg = {
            "bastion": {
                "a": {"host": "ha", "user": "ua", "port": 22, "password": "pa"},
                "b": {"host": "hb", "user": "ub"},
            },
            "host": {
                "na": {"bastion": "a"},
                "nb": {"bastion": "b"},
                "ha": {"via": "hop", "bastion": "a"},
                "hb": {"via": "hop", "bastion": "b"},
                "d": {"via": "direct", "address": "1.1.1.1"},
            },
        }

    def test_bastions_shapes(self):
        self.assertEqual(pool.bastions({}), {})
        flat = {"bastion": {"host": "h", "user": "u"}}
        self.assertEqual(list(pool.bastions(flat)), [pool.DEFAULT_BASTION])
        self.assertEqual(list(pool.bastions(pool.cfg)), ["a", "b"])

    def test_bastion_of(self):
        self.assertEqual(pool.bastion_of("na"), "a")
        self.assertEqual(pool.bastion_of("hb"), "b")
        pool.cfg["host"]["x"] = {}
        with self.assertRaises(pool.ConfigError):  # several bastions, no binding
            pool.bastion_of("x")
        pool.cfg["host"]["y"] = {"bastion": "nope"}
        with self.assertRaises(pool.ConfigError):
            pool.bastion_of("y")
        pool.cfg["bastion"] = {"host": "h", "user": "u"}  # single bastion: implicit
        self.assertEqual(pool.bastion_of("x"), pool.DEFAULT_BASTION)

    def test_validate_requires_binding_when_several(self):
        cfg = {"bastion": pool.cfg["bastion"], "host": {"h1": {"via": "hop"}, "n1": {}}}
        errors, _ = pool.validate_config(cfg)
        self.assertTrue(any("h1" in e and "bastion" in e for e in errors))
        self.assertTrue(any("n1" in e for e in errors))
        cfg["host"] = {"h1": {"via": "hop", "bastion": "zzz"}}
        errors, _ = pool.validate_config(cfg)
        self.assertTrue(any("zzz" in e for e in errors))
        cfg["host"] = {"h1": {"via": "hop", "bastion": "a"}}
        self.assertEqual(pool.validate_config(cfg)[0], [])
        # one bastion: binding is optional
        cfg = {"bastion": {"host": "h", "user": "u"}, "host": {"h1": {"via": "hop"}}}
        self.assertEqual(pool.validate_config(cfg)[0], [])

    def test_validate_checks_each_bastion(self):
        cfg = {"bastion": {"a": {"host": "h", "password": 1}, "b": {"keepalive_interval": "x"}}}
        errors, _ = pool.validate_config(cfg)
        self.assertTrue(any("bastion.a" in e and "password" in e for e in errors))
        self.assertTrue(any("bastion.b" in e and "keepalive_interval" in e for e in errors))

    async def test_drop_only_clears_own_targets(self):
        ca, cb = FakeConn(), FakeConn()
        client = pool._BastionClient("a")
        client.connection_made(ca)
        pool._bastion_conns["a"], pool._bastion_conns["b"] = ca, cb
        ta, tb, td = FakeConn(), FakeConn(), FakeConn()
        pool._target_conns.update({"na": ta, "nb": tb, "d": td})
        with capture():
            client.connection_lost(None)
        self.assertNotIn("a", pool._bastion_conns)
        self.assertIs(pool._bastion_conns["b"], cb)
        self.assertNotIn("na", pool._target_conns)
        self.assertIn("nb", pool._target_conns)
        self.assertIn("d", pool._target_conns)

    async def test_invalidate_only_that_bastion(self):
        ca, cb = FakeConn(), FakeConn()
        pool._bastion_conns["a"], pool._bastion_conns["b"] = ca, cb
        pool._target_conns.update({"na": FakeConn(), "nb": FakeConn()})
        pool._invalidate_bastion("b")
        self.assertTrue(cb.closed)
        self.assertFalse(ca.closed)
        self.assertIn("na", pool._target_conns)
        self.assertNotIn("nb", pool._target_conns)

    async def test_prompt_names_the_bastion_and_uses_its_password(self):
        asked = []

        async def fake_ask(prompt, echo):
            asked.append(prompt)
            return "123456"

        pool._passwords[pool._bpw_key("a")] = "pa"
        client = pool._BastionClient("a")
        with mock.patch.object(pool, "ask", fake_ask), capture():
            resp = await client.kbdint_challenge_received(
                "", "", "", [("Password: ", False), ("Verification code: ", True)])
        pool._passwords.pop(pool._bpw_key("a"), None)
        self.assertEqual(resp, ["pa", "123456"])
        self.assertEqual(asked, ["[a] Verification code: "])

    async def test_heartbeat_pings_every_bastion(self):
        ca, cb = FakeConn(), FakeConn(run_exc=asyncssh.ConnectionLost("x"))
        register(ca), register(cb)
        pool._bastion_conns["a"], pool._bastion_conns["b"] = ca, cb
        with capture():
            self.assertFalse(await pool.heartbeat_once())
        self.assertEqual(ca.commands, ["true"])
        self.assertEqual(cb.commands, ["true"])

    def test_connection_status_rows(self):
        pool._bastion_conns["a"] = FakeConn()
        rows = {r["name"]: r for r in pool.connection_status()}
        self.assertEqual(rows["跳板机 a"]["state"], "connected")
        self.assertEqual(rows["跳板机 b"]["state"], "offline")
        self.assertEqual(rows["ha"]["state"], "via-bastion")
        self.assertEqual(rows["hb"]["state"], "offline")
        self.assertEqual(rows["d"]["state"], "idle")


class ConnectFailureLogTests(PoolTestCase):
    async def test_failed_connect_is_logged_with_hint(self):
        pool.cfg = {"bastion": {"host": "b", "user": "u"},
                    "host": {"zz": {"user": "me", "password": "x"}, "dd": {"via": "direct", "address": "1.1.1.1"}}}
        boom = mock.AsyncMock(side_effect=asyncssh.PermissionDenied("denied"))
        with mock.patch.object(pool, "_get_target", boom), capture() as out:
            with self.assertRaises(asyncssh.PermissionDenied):
                await pool.get_target("zz")
            with self.assertRaises(asyncssh.PermissionDenied):
                await pool.get_target("dd")
        text = out.getvalue()
        self.assertIn("[target zz] connect failed: PermissionDenied", text)
        self.assertIn("hint:", text)  # bastion route + password configured
        self.assertIn("[target dd] connect failed", text)
        self.assertEqual(text.count("hint:"), 1)


class ProbeTests(PoolTestCase):
    async def test_probe_ok_and_failure_never_raise(self):
        pool.cfg = {"bastion": {"host": "b", "user": "u"}, "host": {"n": {}}}
        with mock.patch.object(pool, "run", mock.AsyncMock(return_value=SimpleNamespace(returncode=0))):
            ok, detail = await pool.probe("n")
        self.assertTrue(ok)
        self.assertTrue(detail.endswith("s"))
        with mock.patch.object(pool, "run", mock.AsyncMock(side_effect=asyncssh.PermissionDenied("no"))):
            ok, detail = await pool.probe("n")
        self.assertFalse(ok)
        self.assertIn("PermissionDenied", detail)

    async def test_probe_failed_exit_and_whitelist(self):
        pool.cfg = {"hosts": {"allowed": ["n"]}, "host": {"n": {}, "other": {"via": "hop"}}}
        run = mock.AsyncMock(return_value=SimpleNamespace(returncode=3, stderr="probe failed"))
        with mock.patch.object(pool, "run", run):
            self.assertEqual(await pool.probe("other"), (False, "节点未列入白名单"))
            self.assertEqual(await pool.reconnect_node("other"), (False, "节点未列入白名单"))
            ok, detail = await pool.probe("n")
        self.assertFalse(ok)
        self.assertIn("退出码 3", detail)
        run.assert_awaited_once_with("n", "true", timeout=15)

    async def test_reconnect_keeps_shared_bastion_and_other_node(self):
        pool.cfg = {"bastion": {"host": "b", "user": "u"}, "host": {"n": {}, "other": {}}}
        selected, other, bastion = FakeConn(), FakeConn(), FakeConn()
        pool._target_conns.update(n=selected, other=other)
        pool._bastion_conns["default"] = bastion
        run = mock.AsyncMock(return_value=SimpleNamespace(returncode=0))
        with mock.patch.object(pool, "run", run):
            self.assertTrue((await pool.reconnect_node("n"))[0])
        self.assertTrue(selected.closed)
        self.assertFalse(other.closed)
        self.assertFalse(bastion.closed)
        run.assert_awaited_once_with("n", "true", timeout=15)

    async def test_hop_reconnect_uses_a_fresh_inner_session(self):
        pool.cfg = {"bastion": {"host": "b", "user": "u"}, "host": {"h": {"via": "hop"}}}
        hop = mock.AsyncMock(return_value=SimpleNamespace(returncode=0))
        with mock.patch.object(pool, "_run_hop", hop):
            self.assertTrue((await pool.reconnect_node("h"))[0])
        hop.assert_awaited_once_with("h", "true", 15, None, fresh=True)
        self.assertIn("-S none -o ControlMaster=no", pool.hop_ssh_command("h", "true", 15, fresh=True))

    def test_status_rows_carry_host_key(self):
        pool.cfg = {"bastion": {"host": "b", "user": "u"},
                    "host": {"n": {}, "h": {"via": "hop"}, "d": {"via": "direct", "address": "x"}}}
        rows = pool.connection_status()
        self.assertIsNone(rows[0]["host"])
        self.assertEqual([r["host"] for r in rows[1:]], ["n", "h", "d"])

    async def test_recover_bastion_probes_only_its_allowed_nodes(self):
        pool.cfg = {
            "bastion": {"one": {"host": "one", "user": "me"}, "two": {"host": "two", "user": "me"}},
            "hosts": {"allowed": ["visible", "independent", "other"]},
            "host": {"visible": {"via": "hop", "bastion": "one"}, "hidden": {"bastion": "one"},
                     "independent": {"via": "direct"}, "other": {"bastion": "two"}},
        }
        pool._bastion_conns["one"] = FakeConn()
        pool._prompt_cooldown[pool._bpw_key("one")] = 1
        pool._prompt_cooldown[pool._bpw_key("two")] = 1
        with mock.patch.object(pool, "get_bastion", mock.AsyncMock()) as login, \
                mock.patch.object(pool, "connect_nodes", mock.AsyncMock()) as connect:
            ok, detail = await pool.reconnect_bastion("one")
        self.assertTrue(ok)
        self.assertIn("visible", detail)
        login.assert_awaited_once_with("one")
        connect.assert_awaited_once_with(["visible"])
        self.assertNotIn(pool._bpw_key("one"), pool._prompt_cooldown)
        self.assertEqual(pool._prompt_cooldown.pop(pool._bpw_key("two")), 1)

    async def test_command_is_not_replayed_once_submission_can_have_happened(self):
        process = SimpleNamespace(wait=mock.AsyncMock(side_effect=asyncssh.ConnectionLost("mock disconnect")))
        conn = FakeConn()
        conn.create_process = mock.AsyncMock(return_value=process)
        for route in ("direct", "hop"):
            pool.cfg["host"] = {"test": {"via": route}}
            conn.create_process.reset_mock()
            with mock.patch.object(pool, "get_target", mock.AsyncMock(return_value=conn)), \
                    mock.patch.object(pool, "_ensure_bastion", mock.AsyncMock(return_value=conn)):
                with self.assertRaises(pool.RemoteResultUnknown):
                    await pool.run("test", "true")
            conn.create_process.assert_awaited_once()

    async def test_sftp_write_is_not_replayed_after_loss_of_reply(self):
        conn = FakeConn()

        @contextlib.asynccontextmanager
        async def session():
            yield object()

        conn.start_sftp_client = mock.Mock(side_effect=session)
        write = mock.AsyncMock(side_effect=asyncssh.SFTPConnectionLost("mock disconnect"))
        with mock.patch.object(pool, "get_target", mock.AsyncMock(return_value=conn)):
            with self.assertRaises(pool.RemoteResultUnknown):
                await pool.with_sftp("test", write)
        write.assert_awaited_once()


class BastionRouteAddressTests(PoolTestCase):
    async def test_tunnel_target_uses_address_and_port(self):
        pool.cfg = {"bastion": {"host": "b", "user": "u"},
                    "host": {"zz": {"address": "10.1.2.3", "port": 2200, "user": "me"},
                             "plain": {"user": "me"}}}
        pool._bastion_conns["default"] = FakeConn()
        seen = {}

        async def fake_connect(host, **kw):
            seen[host] = kw
            return FakeConn()

        with mock.patch.object(pool.asyncssh, "connect", fake_connect),                 mock.patch.object(pool, "_host_client_keys", return_value=[]),                 mock.patch.object(pool, "_idle_probe_ok", mock.AsyncMock(return_value=True)):
            await pool.get_target("zz")
            await pool.get_target("plain")
        self.assertEqual(seen["10.1.2.3"]["port"], 2200)
        self.assertIs(seen["10.1.2.3"]["tunnel"], pool._bastion_conns["default"])
        self.assertEqual(seen["plain"]["port"], 22)  # no address: node name is the target

    def test_address_no_longer_warned_for_bastion_route(self):
        cfg = {"bastion": {"host": "b", "user": "u"},
               "host": {"zz": {"address": "10.1.2.3"}, "pw": {"password": "x"}}}
        _, warnings = pool.validate_config(cfg)
        self.assertFalse(any("zz" in w for w in warnings))
        self.assertTrue(any("pw" in w and "password" in w for w in warnings))


class EagerConnectTests(PoolTestCase):
    def setUp(self):
        super().setUp()
        pool._last_error.clear()
        pool.cfg = {"bastion": {"host": "b", "user": "u"},
                    "host": {"a": {}, "h": {"via": "hop"},
                             "d": {"via": "direct", "address": "1.1.1.1"},
                             "pw": {"via": "direct", "address": "2.2.2.2", "auth": "password"}}}

    async def test_connect_nodes_runs_probe_for_every_node_but_awaiting_password(self):
        probed = []

        async def fake_probe(host, timeout=15):
            probed.append(host)
            return (host != "d", "x")

        with mock.patch.object(pool, "probe", fake_probe), capture() as out:
            await pool.connect_nodes(["a", "h", "d", "pw"])
        self.assertEqual(sorted(probed), ["a", "d", "h"])  # pw has no password yet
        text = out.getvalue()
        self.assertIn("[connect] a ok", text)
        self.assertIn("[connect] d failed", text)

    async def test_password_node_with_password_is_connected(self):
        pool._passwords["pw"] = "secret"
        with mock.patch.object(pool, "probe", mock.AsyncMock(return_value=(True, "0.1s"))) as p, capture():
            await pool.connect_nodes(["pw"])
        p.assert_awaited_once()

    async def test_in_background_returns_task_or_none(self):
        self.assertIsNone(pool.connect_in_background([]))
        with mock.patch.object(pool, "probe", mock.AsyncMock(return_value=(True, "0s"))) as p, capture():
            task = pool.connect_in_background(["a", "d"])
            await task
        self.assertEqual(p.await_count, 2)

    async def test_failure_is_recorded_and_shown_in_status(self):
        with mock.patch.object(pool, "run", mock.AsyncMock(side_effect=asyncssh.PermissionDenied("no"))):
            ok, _ = await pool.probe("d")
        self.assertFalse(ok)
        rows = {r["name"]: r for r in pool.connection_status()}
        self.assertEqual(rows["d"]["state"], "offline")
        self.assertIn("PermissionDenied", rows["d"]["detail"])
        with mock.patch.object(pool, "run", mock.AsyncMock(return_value=SimpleNamespace(returncode=0))):
            self.assertTrue((await pool.probe("d"))[0])
        self.assertEqual({r["name"]: r for r in pool.connection_status()}["d"]["state"], "idle")

    def test_apply_config_clears_error_of_changed_node(self):
        pool._last_error["d"] = "x"
        new = {**pool.cfg, "host": {**pool.cfg["host"], "d": {"via": "direct", "address": "9.9.9.9"}}}
        pool.apply_config(new)
        self.assertNotIn("d", pool._last_error)


class BastionRoutePasswordTests(PoolTestCase):
    async def _connect(self, hc):
        pool.cfg = {"bastion": {"host": "b", "user": "u"}, "host": {"n": hc}}
        pool._bastion_conns["default"] = FakeConn()
        seen = {}

        async def fake_connect(host, **kw):
            seen.update(kw)
            return FakeConn()

        keys = mock.Mock(return_value=["KEY"])
        with mock.patch.object(pool.asyncssh, "connect", fake_connect), \
                mock.patch.object(pool, "_host_client_keys", keys), \
                mock.patch.object(pool, "_idle_probe_ok", mock.AsyncMock(return_value=True)):
            await pool.get_target("n")
        return seen

    async def test_password_auth_through_the_tunnel(self):
        pool._passwords["n"] = "s3cret"
        kw = await self._connect({"auth": "password", "user": "me"})
        self.assertEqual(kw["client_factory"]().password_auth_requested(), "s3cret")
        self.assertIsNone(kw["client_keys"])  # no keys offered first
        self.assertIs(kw["tunnel"], pool._bastion_conns["default"])

    async def test_key_auth_is_still_the_default(self):
        kw = await self._connect({"user": "me", "password": "ignored"})
        self.assertEqual(kw["client_keys"], ["KEY"])
        self.assertNotIn("password", kw)

    def test_uses_password(self):
        self.assertTrue(pool._uses_password({"auth": "password"}))
        self.assertTrue(pool._uses_password({"via": "direct", "auth": "password"}))
        self.assertFalse(pool._uses_password({"via": "hop", "auth": "password"}))
        self.assertFalse(pool._uses_password({"password": "x"}))

    def test_validate_password_with_key_auth_warns_only(self):
        base = {"bastion": {"host": "b", "user": "u"}}
        _, w = pool.validate_config({**base, "host": {"n": {"password": "x"}}})
        self.assertTrue(any("n" in x and "password" in x for x in w))
        e, w = pool.validate_config({**base, "host": {"n": {"auth": "password", "password": "x"}}})
        self.assertEqual((e, w), ([], []))
        e, _ = pool.validate_config({**base, "host": {"n": {"auth": "nope"}}})
        self.assertTrue(any("auth" in x for x in e))

    def test_apply_config_collects_password_for_bastion_route(self):
        pool.cfg = {"bastion": {"host": "b", "user": "u"}, "host": {}}
        s = pool.apply_config({"bastion": pool.cfg["bastion"],
                               "host": {"n": {"auth": "password", "password": "pw"},
                                        "m": {"auth": "password"}}})
        self.assertEqual(pool._passwords["n"], "pw")
        self.assertEqual(s["need_password"], ["m"])


class TargetVerificationCodeTests(PoolTestCase):
    """auth="password" nodes that also ask for a verification code."""

    async def test_password_from_config_once_then_code_is_asked(self):
        pool._passwords["zz"] = "s3cret"
        asked = []

        async def fake_ask(prompt, echo):
            asked.append(prompt)
            return "123456"

        client = pool._TargetClient("zz", interactive=True)
        self.assertEqual(client.kbdint_auth_requested(), "")
        with mock.patch.object(pool, "ask", fake_ask), capture():
            resp = await client.kbdint_challenge_received(
                "", "", "", [("Password: ", False), ("Verification code: ", True)])
            # a second password prompt means the first was rejected: ask, don't resend
            resp2 = await client.kbdint_challenge_received("", "", "", [("Password: ", False)])
        self.assertEqual(resp, ["s3cret", "123456"])
        self.assertEqual(resp2, ["123456"])
        self.assertEqual(asked, ["[zz] Verification code: ", "[zz] Password: "])

    async def test_key_auth_target_does_not_do_keyboard_interactive(self):
        client = pool._TargetClient("k")
        self.assertIsNone(client.kbdint_auth_requested())
        self.assertIsNone(client.password_auth_requested())

    async def test_password_nodes_get_a_longer_connect_timeout(self):
        pool.cfg = {"bastion": {"host": "b", "user": "u"},
                    "host": {"n": {"auth": "password"}, "k": {}}}
        pool._bastion_conns["default"] = FakeConn()
        seen = {}

        async def fake_connect(host, **kw):
            seen[host] = kw
            return FakeConn()

        with mock.patch.object(pool.asyncssh, "connect", fake_connect), \
                mock.patch.object(pool, "_host_client_keys", return_value=[]), \
                mock.patch.object(pool, "_idle_probe_ok", mock.AsyncMock(return_value=True)):
            await pool.get_target("n")
            await pool.get_target("k")
        self.assertGreaterEqual(seen["n"]["connect_timeout"], pool.PASSWORD_CONNECT_TIMEOUT)
        self.assertLess(seen["k"]["connect_timeout"], pool.PASSWORD_CONNECT_TIMEOUT)


class DismissedPromptTests(PoolTestCase):
    def setUp(self):
        super().setUp()
        pool._prompt_cooldown.clear()
        pool._passwords.pop("zz", None)

    async def test_dismissed_prompt_is_not_shown_again_until_cooldown_ends(self):
        asked = []

        async def fake_ask(prompt, echo):
            asked.append(prompt)
            return None  # user closed the dialog

        client = pool._TargetClient("zz", interactive=True)
        with mock.patch.object(pool, "ask", fake_ask), capture() as out:
            first = await client.kbdint_challenge_received("", "", "", [("Verification code: ", True)])
            # every retry / reconnect that follows must fail fast, silently
            second = await pool._TargetClient("zz", interactive=True).kbdint_challenge_received(
                "", "", "", [("Verification code: ", True)])
        self.assertEqual((first, second), ([""], [""]))
        self.assertEqual(len(asked), 1)
        self.assertTrue(pool.prompt_cooling("zz"))
        self.assertIn("已取消输入", out.getvalue())
        # other nodes are unaffected
        self.assertFalse(pool.prompt_cooling("other"))

    async def test_cooldown_expires_and_reconnect_all_clears_it(self):
        pool._prompt_cooldown["zz"] = time.monotonic() - 1
        self.assertFalse(pool.prompt_cooling("zz"))
        pool._prompt_cooldown["zz"] = time.monotonic() + 1000
        pool.cfg = {"host": {}}
        await pool.reconnect_all()
        self.assertFalse(pool.prompt_cooling("zz"))

    async def test_empty_answer_is_not_a_dismissal(self):
        client = pool._TargetClient("zz", interactive=True)
        with mock.patch.object(pool, "ask", mock.AsyncMock(return_value="")), capture():
            await client.kbdint_challenge_received("", "", "", [("Verification code: ", True)])
        self.assertFalse(pool.prompt_cooling("zz"))


class InteractiveNodesAreSerialTests(PoolTestCase):
    async def test_password_nodes_connect_one_at_a_time(self):
        pool.cfg = {"bastion": {"host": "b", "user": "u"},
                    "host": {"p1": {"auth": "password"}, "p2": {"auth": "password"},
                             "p3": {"via": "direct", "address": "x", "auth": "password"},
                             "k1": {}, "k2": {}, "k3": {}}}
        pool._passwords.update({"p1": "x", "p2": "x", "p3": "x"})
        active = {"pw": 0, "max_pw": 0, "key": 0, "max_key": 0}

        async def fake_probe(host, timeout=15):
            kind = "pw" if host.startswith("p") else "key"
            active[kind] += 1
            active["max_" + kind] = max(active["max_" + kind], active[kind])
            await asyncio.sleep(0.05)
            active[kind] -= 1
            return True, "0s"

        with mock.patch.object(pool, "probe", fake_probe), capture():
            await pool.connect_nodes(["p1", "p2", "p3", "k1", "k2", "k3"])
        self.assertEqual(active["max_pw"], 1)   # one dialog / one timeout clock at a time
        self.assertGreater(active["max_key"], 1)  # the rest still run concurrently

    async def test_direct_nodes_do_not_queue_behind_bastion_nodes(self):
        pool.cfg = {"bastion": {"host": "b", "user": "u"},
                    "host": {"b1": {}, "b2": {}, "d": {"via": "direct", "address": "x"}}}
        started = []
        gate = asyncio.Event()

        async def fake_probe(host, timeout=15):
            started.append(host)
            if host != "d":
                await gate.wait()
            return True, "0s"

        with mock.patch.object(pool, "probe", fake_probe), capture():
            task = asyncio.create_task(pool.connect_nodes(["b1", "b2", "d"], concurrency=1))
            await asyncio.sleep(0.05)
            self.assertIn("d", started)  # not stuck behind b1 holding the only slot
            gate.set()
            await task

    async def test_bastion_login_gives_up_once_the_prompt_was_dismissed(self):
        import daemon
        pool.cfg = {"bastion": {"host": "b", "user": "u"}}
        pool._prompt_cooldown[pool._bpw_key("default")] = time.monotonic() + 100
        get = mock.AsyncMock(side_effect=asyncssh.PermissionDenied("no"))
        with mock.patch.object(pool, "get_bastion", get), capture() as out:
            ok = await daemon._login_bastion("default")
        self.assertFalse(ok)
        self.assertEqual(get.await_count, 1)  # no 2nd / 3rd attempt, no new dialog
        self.assertIn("已取消输入", out.getvalue())


class BastionPasswordAuthTests(PoolTestCase):
    async def _connect(self, b):
        pool.cfg = {"bastion": {"host": "h", "user": "u", **b}}
        seen = {}

        async def fake_create(factory, host, **kw):
            seen.update(kw)
            return FakeConn(), factory()

        with mock.patch.object(pool.asyncssh, "create_connection", fake_create), \
                mock.patch.object(pool, "_bastion_client_keys", return_value=["KEY"]), capture():
            await pool._connect_bastion("default")
        return seen

    async def test_password_bastion_offers_no_keys_and_no_agent(self):
        kw = await self._connect({"auth": "password"})
        self.assertIsNone(kw["client_keys"])
        self.assertIsNone(kw["agent_path"])

    async def test_default_bastion_still_offers_keys_first(self):
        kw = await self._connect({})
        self.assertEqual(kw["client_keys"], ["KEY"])
        self.assertNotIn("agent_path", kw)


class AuthFailureOnceTests(PoolTestCase):
    """A refused credential must cost ONE attempt, not one per node / sweep."""

    def setUp(self):
        super().setUp()
        pool._last_error.clear()
        pool.cfg = {"bastion": {"host": "b", "user": "u"},
                    "host": {"n1": {}, "n2": {}, "n3": {}, "hp": {"via": "hop"},
                             "d": {"via": "direct", "address": "1.1.1.1"}}}

    async def test_failed_bastion_login_is_not_replayed_by_every_node(self):
        connect = mock.AsyncMock(side_effect=asyncssh.PermissionDenied("bad code"))
        direct = mock.AsyncMock(return_value=FakeConn())
        with mock.patch.object(pool, "_connect_bastion", connect),                 mock.patch.object(pool.asyncssh, "connect", direct), capture() as out:
            with self.assertRaises(asyncssh.PermissionDenied):
                await pool.get_bastion("default")  # the startup login
            await pool.connect_nodes(["n1", "n2", "n3", "hp", "d"])
        self.assertEqual(connect.await_count, 1)
        self.assertEqual(out.getvalue().count("n1 skipped"), 1)
        self.assertIn("依赖的跳板机 bastion 未登录", out.getvalue())
        direct.assert_awaited_once()  # the direct node does not depend on the bastion

    async def test_first_failure_in_a_sweep_spares_the_other_nodes(self):
        # no startup login happened (e.g. nodes added by a config reload)
        connect = mock.AsyncMock(side_effect=asyncssh.PermissionDenied("bad code"))
        with mock.patch.object(pool, "_connect_bastion", connect), capture():
            await pool.connect_nodes(["n1"])
            await pool.connect_nodes(["n2", "n3", "hp"])
        self.assertEqual(connect.await_count, 1)

    async def test_tool_call_may_retry_the_bastion_and_success_clears_the_flag(self):
        pool._bastion_failed["default"] = "PermissionDenied: bad code"
        with mock.patch.object(pool, "_connect_bastion", mock.AsyncMock(return_value=FakeConn())), capture():
            await pool.get_bastion("default")
        self.assertNotIn("default", pool._bastion_failed)

    async def test_reconnect_all_tries_the_bastion_again_once(self):
        pool._bastion_failed["default"] = "PermissionDenied: bad code"
        connect = mock.AsyncMock(side_effect=asyncssh.PermissionDenied("still bad"))
        with mock.patch.object(pool, "_connect_bastion", connect),                 mock.patch.object(pool.asyncssh, "connect", mock.AsyncMock(return_value=FakeConn())), capture():
            await pool.reconnect_all()
        self.assertEqual(connect.await_count, 1)  # 1 login, not 1 + one per node

    async def test_blocked_password_is_never_replayed(self):
        pool._passwords["d"] = "wrong"
        pool._auth_blocked["d"] = "配置里的密码被拒绝"
        connect = mock.AsyncMock(return_value=FakeConn())
        with mock.patch.object(pool.asyncssh, "connect", connect), capture():
            await pool.connect_nodes(["d"])  # startup sweep
            with self.assertRaises(asyncssh.PermissionDenied):
                await pool.run("d", "true")  # lazy call
        connect.assert_not_awaited()
        row = {r["name"]: r for r in pool.connection_status()}["d"]
        self.assertEqual(row["state"], "offline")
        self.assertIn("配置里的密码被拒绝", row["detail"])

    async def test_block_is_lifted_by_reload_reconnect_and_reset(self):
        pool._auth_blocked["d"] = "x"
        pool.apply_config({**pool.cfg, "host": {**pool.cfg["host"], "d": {"via": "direct", "address": "2.2.2.2"}}})
        self.assertNotIn("d", pool._auth_blocked)
        for lift in (pool.reconnect_all, pool.reset_all):
            pool._auth_blocked["d"] = "x"
            with mock.patch.object(pool, "_connect_bastion", mock.AsyncMock(return_value=FakeConn())),                     mock.patch.object(pool, "probe", mock.AsyncMock(return_value=(True, "0s"))), capture():
                await lift()
            self.assertNotIn("d", pool._auth_blocked, lift.__name__)

class ReconnectAfterRejectedPasswordTests(PoolTestCase):
    """Explicit "reconnect nodes" must not silently replay a refused password."""

    def setUp(self):
        super().setUp()
        pool._last_error.clear()
        pool._prompt_cooldown.clear()
        pool.cfg = {"host": {
            "typed": {"via": "direct", "address": "1.1.1.1", "auth": "password"},
            "conf": {"via": "direct", "address": "2.2.2.2", "auth": "password", "password": "fromfile"},
        }}
        pool._passwords.update({"typed": "wrong-typed", "conf": "fromfile"})
        pool._auth_blocked.update({"typed": "x", "conf": "y"})

    async def _reconnect(self, answer):
        used = {}

        async def fake_probe(host, timeout=15):
            used[host] = pool._passwords.get(host)
            return True, "0s"

        ask = mock.AsyncMock(return_value=answer)
        with mock.patch.object(pool, "ask", ask), mock.patch.object(pool, "probe", fake_probe), capture():
            await pool.reconnect_all()
        return ask, used

    async def test_typed_password_is_asked_again_and_config_one_is_kept(self):
        ask, used = await self._reconnect("fresh")
        ask.assert_awaited_once()
        self.assertIn("[typed]", ask.await_args.args[0])
        self.assertEqual(used, {"typed": "fresh", "conf": "fromfile"})

    async def test_dismissed_dialog_leaves_the_node_unconnected_not_replayed(self):
        ask, used = await self._reconnect(None)
        self.assertEqual(used, {"conf": "fromfile"})  # "typed" is awaiting a password, skipped
        self.assertNotIn("wrong-typed", pool._passwords.values())

    async def test_nothing_is_asked_when_no_password_was_rejected(self):
        pool._auth_blocked.clear()
        ask, used = await self._reconnect("fresh")
        ask.assert_not_awaited()
        self.assertEqual(used["typed"], "wrong-typed")  # reconnecting a healthy node keeps its password


if __name__ == "__main__":
    unittest.main()
