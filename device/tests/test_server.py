"""The control socket and garagectl, against a daemon running on a real clock
in a background thread (fake hardware)."""

from __future__ import annotations

import socket
import tempfile
import threading

import pytest

from garaged import cli, fake
from garaged.clock import RealClock
from garaged.config import Config
from garaged.controller import Controller
from garaged.loop import EventLoop
from garaged.server import ControlServer, parse_address, request


def free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


@pytest.fixture(params=["tcp", "unix"])
def address(request):
    if request.param == "unix":
        if not hasattr(socket, "AF_UNIX"):
            pytest.skip("no Unix sockets on this platform")
        # Unix socket paths are limited to ~100 chars, and tmp_path can be longer.
        with tempfile.TemporaryDirectory(prefix="gd") as d:
            yield f"{d}/s.sock"
        return
    yield f"tcp:127.0.0.1:{free_port()}"


@pytest.fixture
def running(address, tmp_path):
    clock = RealClock()
    loop = EventLoop(clock)
    hw = fake.build(loop, clock, travel_s=2.0)
    cfg = Config(hardware="fake", socket=address, snapshot_dir=str(tmp_path / "snaps"))
    ctl = Controller(cfg, hw, loop, clock)
    ctl.start()
    server = ControlServer(address, ctl)
    server.start()
    thread = threading.Thread(target=loop.run_forever, daemon=True)
    thread.start()
    yield address, ctl
    loop.stop()
    thread.join(5)
    server.close()


def test_status_over_the_socket(running):
    address, _ = running
    reply = request(address, {"op": "status"})
    assert reply["ok"] is True
    assert reply["state"] == "CLOSED"


def test_command_over_the_socket(running):
    address, ctl = running
    reply = request(address, {"op": "command", "intent": "open", "source": "cli"})
    assert (reply["ok"], reply["code"], reply["state"]) == (True, "pressed", "OPENING")
    reply = request(address, {"op": "command", "intent": "close"})
    assert (reply["ok"], reply["code"]) == (False, "refused")
    assert len(ctl.hw.relay.pulses) == 1


def test_bad_requests_get_an_error_not_a_crash(running):
    address, _ = running
    assert request(address, {"op": "nope"})["ok"] is False
    assert request(address, {"op": "sim", "action": "set", "position": "roof"})["ok"] is False
    assert request(address, {"op": "status"})["ok"] is True  # still serving


class _Control:
    """Stands in for ControlServer: records what the handler asks it."""

    def __init__(self) -> None:
        self.requests: list[dict] = []

    def handle(self, req: dict) -> dict:
        self.requests.append(req)
        return {"ok": True}


def _handle(line: bytes, wfile) -> _Control:
    """Run the socket handler on one request without a real socket."""
    import io as _io

    from garaged.server import _Handler

    control = _Control()
    h = _Handler.__new__(_Handler)
    h.rfile, h.wfile = _io.BytesIO(line), wfile
    h.server = type("S", (), {"control": control})()
    h.handle()
    return control


def test_a_cut_off_command_is_never_acted_on():
    # garaged-lan killed mid-write: the whole command arrived but no newline.
    import io as _io

    out = _io.BytesIO()
    control = _handle(b'{"op":"command","intent":"open","source":"cli"}', out)
    assert control.requests == []
    assert out.getvalue() == b""


def test_a_client_that_leaves_before_the_answer_is_no_error(caplog):
    import logging

    class Gone:
        def write(self, _b):
            raise BrokenPipeError(32, "Broken pipe")

    caplog.set_level(logging.INFO, logger="garaged.server")
    control = _handle(b'{"op":"status"}\n', Gone())  # no exception
    assert control.requests == [{"op": "status"}]
    assert "client left before the answer (op status)" in caplog.text


def test_garagectl_status_and_commands(running, capsys):
    address, _ = running
    assert cli.main(["--socket", address, "status"]) == 0
    assert capsys.readouterr().out.startswith("CLOSED for ")
    assert cli.main(["--socket", address, "close"]) == 0
    assert "noop" in capsys.readouterr().out
    assert cli.main(["--socket", address, "open"]) == 0
    assert "pressed" in capsys.readouterr().out
    assert cli.main(["--socket", address, "press"]) == 1  # moving: refused
    assert "refused" in capsys.readouterr().out


def test_garagectl_sim_and_snapshot(running, capsys):
    address, ctl = running
    assert cli.main(["--socket", address, "sim", "set", "open"]) == 0
    assert cli.main(["--socket", address, "--json", "status"]) == 0
    assert cli.main(["--socket", address, "snapshot"]) == 0
    assert "saved " in capsys.readouterr().out


def test_garagectl_when_the_daemon_is_not_running(capsys):
    assert cli.main(["--socket", f"tcp:127.0.0.1:{free_port()}", "status"]) == 2
    assert "can't reach garaged" in capsys.readouterr().err


def test_tcp_only_on_loopback():
    with pytest.raises(ValueError):
        parse_address("tcp:0.0.0.0:7878")
    with pytest.raises(ValueError):
        parse_address("tcp:192.168.12.50:7878")
    assert parse_address("tcp:127.0.0.1:7878") == ("tcp", ("127.0.0.1", 7878))


def test_format_status():
    text = cli.format_status(
        {
            "state": "OPEN",
            "state_since": 1000.0,
            "source": "app",
            "reason": "arrived",
            "fault": None,
            "warning": None,
            "reeds": {"closed": False, "open": True},
            "hardware": "fake",
            "version": "0.2.0",
        },
        now=1000.0 + 5400,
    )
    assert text.splitlines()[0].startswith("OPEN for 1h 30m")
    assert "closed=off open=on" in text


def test_garagectl_log(running, capsys):
    address, _ = running
    assert cli.main(["--socket", address, "log"]) == 0
    out = capsys.readouterr().out
    assert "UNKNOWN -> CLOSED" in out and "boot" in out
    assert out.strip().endswith("travel: no full runs yet")


def test_log_format_with_travel_stats():
    at = 1_800_000_000.0
    events = [
        {"old": "CLOSED", "new": "OPENING", "reason": "pressed", "source": "app", "at": at},
        {
            "old": "OPENING",
            "new": "OPEN",
            "reason": "arrived",
            "source": "app",
            "at": at + 13,
            "travel_s": 12.9,
        },
        {"old": "OPEN", "new": "CLOSING", "reason": "departed", "source": "local", "at": at + 60},
        {
            "old": "CLOSING",
            "new": "CLOSED",
            "reason": "arrived",
            "source": "local",
            "at": at + 72,
            "travel_s": 12.3,
        },
        {"old": "CLOSED", "new": "OPENING", "reason": "departed", "source": "local", "at": at + 90},
        {
            "old": "OPENING",
            "new": "OPEN",
            "reason": "arrived",
            "source": "local",
            "at": at + 103,
            "travel_s": 13.0,
        },
    ]
    out = cli.format_log(events, n=2).splitlines()
    assert len(out) == 3  # the last 2 events, then the stats
    assert "12.9" not in out[0] and " 13.0 s" in out[1]
    assert (
        out[2]
        == "travel: open 12.9-13.0 s (median 12.9, 2 runs) | close 12.3-12.3 s (median 12.3, 1 run)"
    )
