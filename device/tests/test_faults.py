"""What garaged does when something around it goes wrong: a relay that won't
let go, a full disk, a half-written file, a clock that's set late, a hung
helper. Each of these was a bug found by review on Dec 23, 2026; the rule they
share is that only a stuck relay may stop the daemon."""

from __future__ import annotations

import errno
import json
import threading
import time

import pytest
from test_lan import DAY, acl_doc, payload
from test_live import LIVE_CFG, Live

from garaged import lan as lan_module
from garaged.clock import FakeClock, RealClock
from garaged.controller import RelayStuckError
from garaged.lan import AclStore, AuditQueue, LanControl
from garaged.live import OFF, ON
from garaged.loop import EventLoop
from garaged.machine import DoorState
from garaged.server import ControlServer
from garaged.wan import WanLog

S = DoorState


def full_disk(*_args, **_kwargs):
    raise OSError(errno.ENOSPC, "No space left on device")


# -- a stuck relay stops the daemon, whoever asked for the press ----------------------


def stick_relay(rig) -> None:
    def off() -> None:
        raise OSError("gpio gone")

    rig.relay.off = off


def test_a_stuck_relay_ends_the_loop_when_garagectl_pressed(rig):
    stick_relay(rig)
    future = rig.loop.submit(lambda: rig.ctl.command("open", "cli"))
    with pytest.raises(RelayStuckError):
        rig.advance(0)  # what run_forever does: the daemon ends, ExecStopPost pulls the pin low
    with pytest.raises(RelayStuckError):  # and garagectl hears why
        future.result(timeout=0)


def test_a_stuck_relay_ends_the_loop_when_the_lan_pressed(rig, tmp_path):
    acl = AclStore(tmp_path / "lan", rig.clock, 7 * DAY)
    acl.receive(payload(acl_doc(Mom="active")))
    queue = AuditQueue(tmp_path / "lan" / "audit.jsonl", rig.clock)
    control = LanControl(rig.ctl, acl, queue, rig.clock)
    stick_relay(rig)
    req = {"id": "h-stuckrelay1", "intent": "open", "person": "sub-mom", "key": "keyMom"}
    rig.loop.submit(lambda: control._command(req))
    with pytest.raises(RelayStuckError):
        rig.advance(0)


def test_an_ordinary_error_goes_to_the_caller_and_the_loop_carries_on(rig):
    future = rig.loop.submit(lambda: 1 // 0)
    rig.advance(1)
    with pytest.raises(ZeroDivisionError):
        future.result(timeout=0)


def test_a_relay_that_fails_switching_on_is_still_switched_off(rig):
    calls = []

    def on() -> None:
        calls.append("on")
        raise OSError("gpio busy")

    off = rig.relay.off
    rig.relay.on = on
    rig.relay.off = lambda: (calls.append("off"), off())
    with pytest.raises(OSError, match="gpio busy"):
        rig.cmd("open")
    assert calls == ["on", "off"]  # it may have closed the contact before failing


# -- both reeds on: pressing doesn't hide the fault for good ---------------------------


def test_a_press_with_both_reeds_on_goes_back_to_fault(make_rig):
    rig = make_rig(motion_check=False)
    rig.relay.on_release.clear()  # the opener is off: a press moves nothing
    rig.hw.open_reed.set(True)
    rig.advance(1)
    assert rig.state == S.FAULT
    assert rig.cmd("press").code == "pressed"
    assert rig.state == S.UNKNOWN  # it may be moving
    rig.advance(rig.cfg.travel_timeout_s + 1)
    assert (rig.state, rig.ctl.machine.fault) == (S.FAULT, "both_reeds")


# -- the allow-list and a bad disk -----------------------------------------------------


def test_a_full_disk_doesnt_stop_the_daemon_when_the_list_arrives(rig, tmp_path, monkeypatch):
    # The list is retained: it comes back on every connect, so an exception
    # here restarted garaged in a loop for as long as the disk was full.
    store = AclStore(tmp_path / "lan", rig.clock, 7 * DAY)
    monkeypatch.setattr(lan_module, "_write_atomic", full_disk)
    store.receive(payload(acl_doc(Mom="active")))
    assert store.find("sub-mom", "keyMom") is not None  # used from memory
    assert store.fresh()


@pytest.mark.parametrize("at", ["Infinity", "NaN"])
def test_a_list_with_a_silly_date_is_refused(rig, tmp_path, at):
    # Infinity would be "newer" than every later list, for good.
    store = AclStore(tmp_path / "lan", rig.clock, 7 * DAY)
    raw = json.dumps(acl_doc()).replace('"published_at": 1.0', f'"published_at": {at}')
    assert at in raw
    assert not store.receive(raw.encode())


# -- the audit queue after a power cut ---------------------------------------------------

GOOD = {"id": "h-good000001", "at": 5.0, "received_at": 5.0, "done_at": 5.4, "ok": True}


@pytest.mark.parametrize(
    "damage",
    [b"\xff\xfe\x81garbage", b"[1, 2]", b'"text"', b"null", b'{"id": "h-noattime01"}', b"{}"],
)
def test_a_damaged_audit_line_is_skipped(tmp_path, damage):
    path = tmp_path / "audit.jsonl"
    path.write_bytes(damage + b"\n" + json.dumps(GOOD).encode() + b"\n")
    queue = AuditQueue(path, FakeClock())
    assert [e["id"] for e in queue.entries] == ["h-good000001"]
    assert queue.message(queue.entries[0])["api_at"] == 5.0


def test_an_entry_after_a_torn_line_isnt_lost(tmp_path):
    # The power went mid-write: the file ends without a newline.
    path = tmp_path / "audit.jsonl"
    path.write_bytes(json.dumps(GOOD).encode() + b'\n{"id": "h-torn')
    AuditQueue(path, FakeClock()).add({**GOOD, "id": "h-after00001"})
    again = AuditQueue(path, FakeClock())
    assert [e["id"] for e in again.entries] == ["h-good000001", "h-after00001"]


# -- the WAN log and a clock set late ----------------------------------------------------


def test_setting_the_clock_after_a_power_cut_isnt_an_outage():
    clock = FakeClock()
    wan = WanLog(clock, None)
    clock.sleep(5)
    clock.jump_wall(6 * 3600)  # NTP: the Pi's clock was 6 h behind
    assert wan.connected() == []


def test_an_outage_is_as_long_as_it_was_whatever_the_clock_did():
    clock = FakeClock()
    wan = WanLog(clock, None)
    wan.connected()
    wan.disconnected("keepalive timeout")
    clock.sleep(120)
    clock.jump_wall(3600)
    [rec] = wan.connected()
    assert rec["down_s"] == 120
    assert rec["up_at"] == pytest.approx(clock.wall(), abs=0.01)
    assert rec["up_at"] - rec["down_at"] == pytest.approx(120, abs=0.01)


# -- live video: a stop that overtakes the start, and a hung helper --------------------------


def test_a_stop_while_starting_leaves_nothing_running(make_rig):
    """The stop's work got ahead of the start's: the camera was started after
    it was stopped, and streamed to nobody until a restart."""
    live = Live(make_rig(**LIVE_CFG))
    live.lv.request(fresh=True, source="app (Mom)")
    live.lv.stop("closed the app")
    live.threads.jobs.reverse()  # the stop's thread runs first
    live.settle()
    assert live.lv.state == OFF
    assert not live.cam.streaming
    assert all(p.stdin_closed for p in live.spawn.procs)
    live.tap()  # and the next tap works
    assert live.lv.state == ON and live.cam.streaming


def test_a_tap_after_a_stop_isnt_lost_when_the_start_failed(make_rig):
    live = Live(make_rig(**LIVE_CFG))
    ok = live.lv.camera.start_stream

    def fail(*_a):
        raise RuntimeError("camera busy")

    live.lv.camera.start_stream = fail
    live.lv.request(fresh=True, source="app (Mom)")
    live.lv.stop("closed the app")
    live.lv.request(fresh=True, source="app (Mom)")  # opened it again
    live.threads.jobs[:1], start = [], live.threads.jobs[0]
    start()  # fails, after the stop was asked for
    live.lv.camera.start_stream = ok
    live.settle()
    assert live.lv.state == ON and live.cam.streaming


class HungPipe:
    """A helper that stopped reading: a write blocks until it's killed."""

    def __init__(self) -> None:
        self.killed = threading.Event()
        self.writing = threading.Event()

    def write(self, _data) -> None:
        self.writing.set()
        assert self.killed.wait(20), "nobody killed the hung helper"
        raise BrokenPipeError

    def flush(self) -> None: ...

    def close(self) -> None: ...


def test_a_hung_helper_cant_hold_up_the_stop(make_rig):
    live = Live(make_rig(**LIVE_CFG))
    live.tap()
    pipe = live.proc.stdin = HungPipe()
    live.proc.kill = pipe.killed.set
    encoder = threading.Thread(target=lambda: live.cam.feed_frame(b"f", True, 0), daemon=True)
    encoder.start()
    assert pipe.writing.wait(5)
    # The real camera waits for its encoder thread when it stops.
    stop_stream = live.cam.stop_stream
    live.cam.stop_stream = lambda: (encoder.join(20), stop_stream())
    t0 = time.monotonic()
    live.lv.stop("camera stalled")
    live.settle()
    assert time.monotonic() - t0 < 5
    assert live.lv.state == OFF


# -- the control socket, for real ------------------------------------------------------------


@pytest.fixture
def daemon_loop(tmp_path, make_rig):
    """A rig whose loop runs on its own thread in real time, with the TCP
    control socket: garagectl's whole path, on any OS."""
    rig = make_rig()
    loop = EventLoop(RealClock())
    rig.ctl.loop = loop
    server = ControlServer("tcp:127.0.0.1:0", rig.ctl)
    server.start()
    failed: list[BaseException] = []

    def run() -> None:
        try:
            loop.run_forever()
        except BaseException as exc:
            failed.append(exc)

    thread = threading.Thread(target=run, daemon=True)
    thread.start()
    host, port = server._server.server_address
    yield rig, f"tcp:{host}:{port}", thread, failed
    loop.stop()
    thread.join(5)
    server.close()


def test_garagectl_gets_the_error_and_the_daemon_stops_on_a_stuck_relay(daemon_loop):
    from garaged.server import request

    rig, address, thread, failed = daemon_loop
    assert request(address, {"op": "status"})["state"] == "CLOSED"
    stick_relay(rig)
    reply = request(address, {"op": "command", "intent": "open"})
    assert reply["ok"] is False and "gpio gone" in reply["message"]
    thread.join(5)
    assert not thread.is_alive()
    assert isinstance(failed[0], RelayStuckError)
