"""Live video on demand: when it starts and stops, what goes to the helper,
and the MQTT requests that drive it. The camera and the helper process are
fakes; real streaming is checked on the Pi with device/live's live-check."""

from __future__ import annotations

import functools
import io
import json
import sys

import pytest
from test_cloud import ACKS, Cloud

from garaged.cloud import Rejected, parse_live_request
from garaged.live import HEADER, OFF, ON, STARTING, STOPPING, LiveStream

LIVE = "garage/door-1/live"


class FakeProc:
    def __init__(self) -> None:
        self.stdin = io.BytesIO()
        self.stdout = io.BytesIO()  # events, set by the test before reading
        self.returncode: int | None = None
        self.stdin_closed = False
        self.killed = False

    def wait(self, timeout=None) -> int:
        self.returncode = 0 if self.returncode is None else self.returncode
        return self.returncode

    def poll(self):
        return self.returncode

    def terminate(self) -> None:
        self.returncode = -15

    def kill(self) -> None:
        self.killed = True
        self.returncode = -9


class Spawner:
    def __init__(self) -> None:
        self.procs: list[FakeProc] = []
        self.args: list[list[str]] = []

    def __call__(self, args):
        self.args.append(args)
        proc = FakeProc()
        # BytesIO.close() would lose what was written; record it instead.
        proc.stdin.close = lambda p=proc: setattr(p, "stdin_closed", True)
        self.procs.append(proc)
        return proc


class Threads:
    """Worker-thread jobs, run when the test says so. The event reader is
    kept separately so a test can feed it lines first."""

    def __init__(self) -> None:
        self.jobs: list = []

    def __call__(self, fn) -> None:
        self.jobs.append(fn)

    def run(self) -> None:
        while self.jobs:
            self.jobs.pop(0)()


LIVE_CFG = dict(
    iot_endpoint="abc-ats.iot.ca-central-1.amazonaws.com",
    live_credentials_endpoint="xyz.credentials.iot.ca-central-1.amazonaws.com",
    live_helper=sys.executable,  # any file that exists
)


class Live:
    def __init__(self, rig) -> None:
        self.rig = rig
        self.spawn = Spawner()
        self.threads = Threads()
        self.cam = rig.hw.camera
        self.lv = LiveStream(rig.cfg, self.cam, rig.loop, rig.clock, self.spawn, self.threads)
        self.readers: list = []

    def tap(self, source: str = "app (Mom)"):
        r = self.lv.request(fresh=True, source=source)
        self.settle()
        return r

    def renew(self):
        r = self.lv.request(fresh=False)
        self.settle()
        return r

    def settle(self) -> None:
        """Run start/stop work (not the event readers) and the loop."""
        for _ in range(5):
            jobs, self.threads.jobs = self.threads.jobs, []
            for job in jobs:
                if isinstance(job, functools.partial) and job.func == self.lv._read_events:
                    self.readers.append(job)  # run by the test, after it sets stdout
                else:
                    job()
            self.rig.advance(0)

    def advance(self, seconds: float, frames: bool = True) -> None:
        """Time passes, with the camera sending a frame every second (so the
        stall check is happy) unless frames=False."""
        while seconds > 0:
            step = min(1.0, seconds)
            if frames:
                self.cam.feed_frame(b"f", False, 0)
            self.rig.advance(step)
            self.settle()
            seconds -= step

    def event(self, **ev) -> None:
        self.lv._event(self.lv._generation, ev)

    @property
    def proc(self) -> FakeProc:
        return self.spawn.procs[-1]


@pytest.fixture
def live(make_rig):
    return Live(make_rig(**LIVE_CFG))


def test_tap_starts_helper_then_camera(live):
    ok, code, _ = live.lv.request(fresh=True, source="app (Mom)")
    assert ok and code == "starting" and live.lv.state == STARTING
    live.settle()
    assert live.lv.state == ON
    assert live.cam.streaming
    s = live.cam.stream_settings
    assert (s.width, s.height, s.fps, s.min_fps, s.bitrate) == (960, 720, 15, 10, 1_200_000)
    args = live.spawn.args[0]
    assert args[0] == sys.executable
    assert args[args.index("-region") + 1] == "ca-central-1"
    assert args[args.index("-channel") + 1] == "garage-door-1"
    assert args[args.index("-role-alias") + 1] == "garage-door-1-live"
    assert args[args.index("-key") + 1] == "/etc/garaged/certs/device.key"
    assert args[args.index("-cache") + 1].endswith("live-channel.json")
    # A second tap while on: same stream, no new helper.
    assert live.tap()[1] == "streaming"
    assert len(live.spawn.procs) == 1


def test_frames_go_to_the_helper_with_a_header(live):
    live.tap()
    live.cam.feed_frame(b"\x00\x00\x00\x01\x65abc", True, 1_000_000)
    live.cam.feed_frame(b"\x00\x00\x00\x01\x41d", False, 1_066_666)
    data = live.proc.stdin.getvalue()
    n, ts, flags = HEADER.unpack_from(data, 0)
    assert (n, ts, flags) == (8, 1_000_000, 1)
    assert data[HEADER.size : HEADER.size + n] == b"\x00\x00\x00\x01\x65abc"
    n2, ts2, flags2 = HEADER.unpack_from(data, HEADER.size + n)
    assert (n2, ts2, flags2) == (6, 1_066_666, 0)
    assert live.lv.frames_sent == 2


def test_stops_when_the_app_stops_renewing(live):
    live.tap()
    for _ in range(4):  # watching for 2 minutes, renewing every 30 s
        live.advance(30)
        assert live.renew()[1] == "streaming"
    live.advance(59)
    assert live.lv.state == ON
    live.advance(1.5)
    assert live.lv.state == OFF
    assert not live.cam.streaming
    assert live.proc.stdin_closed
    assert live.lv.last_stop == "app stopped asking"
    # A late renewal doesn't bring it back; a tap does.
    assert live.renew() == (False, "stopped", "live view has stopped; tap to watch again")
    assert live.tap()[1] == "starting"
    assert live.lv.state == ON and len(live.spawn.procs) == 2


def test_ten_minutes_after_the_last_tap_even_with_renewals(live):
    live.tap()
    for _ in range(19):
        live.advance(30)
        live.renew()
    assert live.lv.state == ON  # 9.5 min
    live.advance(30)
    live.renew()
    live.advance(0.5)
    assert live.lv.state == OFF
    assert live.lv.last_stop == "10-minute limit"
    assert live.renew()[1] == "stopped"


def test_another_tap_gives_another_ten_minutes(live):
    live.tap()
    for _ in range(18):  # 9 min
        live.advance(30)
        live.renew()
    live.tap()  # someone taps again
    for _ in range(10):  # 5 more minutes
        live.advance(30)
        live.renew()
    assert live.lv.state == ON


def test_stops_soon_after_the_last_viewer_leaves(live):
    live.tap()
    live.event(event="peers", count=1)
    live.event(event="peers", count=0)
    live.advance(15)
    live.renew()
    live.event(event="peers", count=1)  # came back (e.g. Wi-Fi to cellular)
    live.advance(30)
    assert live.lv.state == ON
    live.renew()
    live.event(event="peers", count=0)
    live.advance(19)
    assert live.lv.state == ON
    live.advance(1.5)
    assert live.lv.state == OFF and live.lv.last_stop == "no one watching"


def test_no_viewer_yet_is_not_lingering(live):
    live.tap()
    live.event(event="peers", count=0)
    live.advance(40)
    assert live.lv.state == ON  # still waiting for the phone (idle timer: 60 s)


def test_stalled_camera_stops_the_stream(live):
    live.tap()
    live.advance(15)
    assert live.lv.state == ON
    live.advance(12.5, frames=False)  # checked every 6 s: caught within 12
    assert live.lv.state == OFF
    assert live.lv.last_stop == "camera stalled"
    assert "no video frames" in live.lv.last_error


def test_keyframe_requests_reach_the_encoder(live):
    live.tap()
    live.event(event="keyframe")
    live.event(event="keyframe")
    assert live.cam.key_frames_forced == 2


def test_events_are_read_from_helper_stdout(live):
    live.tap()
    live.proc.stdout = io.BytesIO(b'{"event":"ready"}\nnot json\n{"event":"peers","count":2}\n')
    for reader in live.readers:
        reader()
    live.rig.advance(0)
    assert live.lv.viewers == 2
    # stdout ended: the helper exited on its own, so the stream stops.
    live.settle()
    assert live.lv.state == OFF
    assert live.lv.last_stop == "helper exited"
    assert "exited" in live.lv.last_error


def test_missing_helper_fails_cleanly(make_rig, tmp_path):
    lv = Live(make_rig(**{**LIVE_CFG, "live_helper": str(tmp_path / "nope")}))
    ok, code, _ = lv.tap()
    assert lv.lv.state == OFF
    assert "missing" in lv.lv.last_error
    assert not lv.cam.streaming
    assert lv.renew()[1] == "stopped"


def test_camera_failure_ends_the_helper(live):
    def broken(sink, settings):
        raise RuntimeError("no camera found")

    live.cam.start_stream = broken
    live.tap()
    assert live.lv.state == OFF
    assert live.lv.last_error == "no camera found"
    assert live.proc.stdin_closed


def test_tap_while_stopping_starts_again(live):
    live.tap()
    live.lv.stop("test")
    assert live.lv.state == STOPPING
    assert live.lv.request(fresh=True, source="app (Dad)")[1] == "starting"
    live.settle()
    assert live.lv.state == ON and len(live.spawn.procs) == 2


def test_broken_pipe_is_not_fatal(live):
    live.tap()

    def boom(_):
        raise BrokenPipeError

    live.proc.stdin.write = boom
    live.cam.feed_frame(b"x", True, 1)
    live.cam.feed_frame(b"y", False, 2)
    assert live.lv.frames_sent == 0


def test_close_stops_synchronously(live):
    live.tap()
    live.lv.close()
    assert live.lv.state == OFF and not live.cam.streaming and live.proc.stdin_closed


def test_status(live):
    assert live.lv.status()["state"] == "off"
    live.tap()
    live.event(event="peers", count=1)
    s = live.lv.status()
    assert s["state"] == "on" and s["viewers"] == 1 and s["ends_in"] == 60
    assert s["last_source"] == "app (Mom)"


# -- MQTT ----------------------------------------------------------------------------


def test_parse_live_request():
    now = 1_800_000_000.0
    req = parse_live_request(
        json.dumps(
            {"id": "l-1", "issued_at": now, "action": "start", "source": "app (Mom)"}
        ).encode(),
        now,
        10,
        2,
    )
    assert (req.id, req.action, req.source) == ("l-1", "start", "app (Mom)")
    with pytest.raises(Rejected) as e:
        parse_live_request(
            json.dumps({"id": "l-2", "issued_at": now, "action": "record"}).encode(), now, 10, 2
        )
    assert e.value.code == "invalid"
    with pytest.raises(Rejected) as e:
        parse_live_request(
            json.dumps({"id": "l-3", "issued_at": now - 60, "action": "start"}).encode(), now, 10, 2
        )
    assert e.value.code == "expired"


def test_live_topic_only_subscribed_when_configured(make_rig):
    plain = Cloud(make_rig())
    plain.online()
    assert LIVE not in [t for t, _ in plain.mqtt.subscribed]

    rig = make_rig(**LIVE_CFG)
    lv = Live(rig)
    cloud = Cloud(rig)
    cloud.link.live = lv.lv
    cloud.online()
    assert (LIVE, 1) in cloud.mqtt.subscribed


def test_start_over_mqtt_is_acked_and_renew_is_not(make_rig):
    rig = make_rig(**LIVE_CFG)
    lv = Live(rig)
    cloud = Cloud(rig)
    cloud.link.live = lv.lv
    cloud.online()
    now = cloud.now()
    cloud.mqtt.deliver(
        LIVE, {"id": "l-1", "issued_at": now, "ttl": 10, "action": "start", "source": "app (Mom)"}
    )
    rig.advance(0)
    lv.settle()
    ack = cloud.mqtt.on(ACKS)[-1]
    assert ack["id"] == "l-1" and ack["ok"] and ack["code"] == "starting"
    assert lv.lv.state == ON and lv.lv.last_source == "app (Mom)"

    acks = len(cloud.mqtt.on(ACKS))
    cloud.mqtt.deliver(LIVE, {"id": "l-2", "issued_at": now, "action": "renew"})
    cloud.mqtt.deliver(LIVE, {"id": "l-2", "issued_at": now, "action": "renew"})  # duplicate
    rig.advance(0)
    assert len(cloud.mqtt.on(ACKS)) == acks
    assert lv.lv.status()["ends_in"] == 60
