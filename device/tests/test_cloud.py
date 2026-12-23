"""The AWS IoT link on fake hardware, with a fake MQTT client: command checks
(ttl, clock skew, duplicates), acks, and the shadow (reported only, restored
state_since after a restart, reconnects, heartbeat)."""

from __future__ import annotations

import json
import logging
from types import SimpleNamespace

import pytest

from garaged import daemon
from garaged.cli import format_status
from garaged.cloud import GET_TIMEOUT_S, CloudLink, Rejected, move_record, parse_command
from garaged.config import Config
from garaged.machine import DoorState, Transition

S = DoorState
TRAVEL = 13.2
COMMANDS = "garage/door-1/commands"
SNAPSHOTS = "garage/door-1/snapshots"
ACKS = "garage/door-1/acks"
SHADOW = "$aws/things/garage-door-1/shadow"


class Reason:
    def __init__(self, failure: bool = False) -> None:
        self.is_failure = failure

    def __str__(self) -> str:
        return "Unspecified error" if self.is_failure else "Success"


class FakeMqtt:
    """Stands in for paho.mqtt.client.Client. Callbacks run on the calling
    thread, like paho's network thread would; the link posts to the loop."""

    def __init__(self, cfg: Config) -> None:
        self.cfg = cfg
        self.subscribed: list[tuple[str, int]] = []
        self.published: list[tuple[str, dict]] = []
        self._mid = 0

    # paho API used by CloudLink
    def connect_async(self, host: str, port: int, keepalive: int) -> None:
        self.host, self.port = host, port

    def loop_start(self) -> None: ...

    def loop_stop(self) -> None: ...

    def disconnect(self) -> None: ...

    def subscribe(self, topics):
        self.subscribed.extend(topics)
        self._mid += 1
        return 0, self._mid

    def publish(self, topic: str, payload: str, qos: int = 0):
        self.published.append((topic, json.loads(payload)))

    # test helpers
    def connect(self) -> None:
        self.on_connect(self, None, None, Reason(), None)
        self.on_subscribe(self, None, self._mid, [Reason()], None)

    def drop(self) -> None:
        self.on_disconnect(self, None, None, Reason(failure=True), None)

    def deliver(self, topic: str, payload) -> None:
        if not isinstance(payload, bytes):
            payload = json.dumps(payload).encode()
        self.on_message(self, None, SimpleNamespace(topic=topic, payload=payload))

    def on(self, topic: str) -> list[dict]:
        return [doc for t, doc in self.published if t == topic]


class Cloud:
    def __init__(self, rig) -> None:
        self.rig = rig
        self.link = CloudLink(rig.cfg, rig.ctl, rig.loop, rig.clock, client_factory=FakeMqtt)
        self.mqtt: FakeMqtt = self.link.client
        self.link.start()

    def now(self) -> float:
        return self.rig.clock.wall()

    def online(self, shadow: dict | None = None) -> None:
        """Connect and answer the boot-time shadow get (404 if shadow is None)."""
        self.mqtt.connect()
        self.rig.advance(0)
        if shadow is None:
            self.mqtt.deliver(f"{SHADOW}/get/rejected", {"code": 404, "message": "No shadow"})
        else:
            self.mqtt.deliver(f"{SHADOW}/get/accepted", {"state": {"reported": shadow}})
        self.rig.advance(0)

    def send(self, intent: str, age: float = 0.1, **fields) -> None:
        cmd = {"id": fields.pop("id", f"c-{intent}"), "intent": intent}
        cmd |= {"issued_at": self.now() - age, "ttl": 10, **fields}
        self.mqtt.deliver(COMMANDS, cmd)
        self.rig.advance(0)

    def acks(self) -> list[dict]:
        return self.mqtt.on(ACKS)

    def reports(self) -> list[dict]:
        return self.mqtt.on(f"{SHADOW}/update")

    def reported(self) -> dict:
        return self.reports()[-1]["state"]["reported"]


@pytest.fixture
def cloud(rig):
    return Cloud(rig)


@pytest.fixture
def make_cloud(make_rig):
    def make(start: str = "closed", **cfg) -> Cloud:
        return Cloud(make_rig(start=start, **cfg))

    return make


# -- subscriptions: commands and shadow replies, never desired ------------------------


def test_subscribes_to_commands_and_shadow_replies_but_never_delta(cloud):
    cloud.mqtt.connect()
    topics = {t for t, _ in cloud.mqtt.subscribed}
    assert topics == {
        COMMANDS,
        SNAPSHOTS,
        f"{SHADOW}/get/accepted",
        f"{SHADOW}/get/rejected",
        f"{SHADOW}/update/rejected",
    }
    assert dict(cloud.mqtt.subscribed)[COMMANDS] == 1
    assert not any("delta" in t or "desired" in t or "#" in t or "+" in t for t in topics)
    assert cloud.mqtt.port == 8883


def test_resubscribes_on_every_connect(cloud):
    cloud.online()
    cloud.mqtt.drop()
    cloud.rig.advance(1)
    cloud.mqtt.connect()
    assert [t for t, _ in cloud.mqtt.subscribed].count(COMMANDS) == 2


# -- commands ---------------------------------------------------------------------------


def test_fresh_command_presses_and_acks(cloud):
    cloud.online()
    cloud.send("open", id="abc-1")
    rig = cloud.rig
    assert len(rig.relay.pulses) == 1
    assert rig.state == S.OPENING
    assert rig.ctl.machine.source == "app"
    [ack] = cloud.acks()
    assert ack | {"received_at": 0, "done_at": 0} == {
        "id": "abc-1",
        "ok": True,
        "code": "pressed",
        "message": "opening",
        "state": "OPENING",
        "received_at": 0,
        "done_at": 0,
    }
    assert ack["done_at"] >= ack["received_at"]


def test_source_from_the_command_is_recorded(cloud):
    cloud.online()
    cloud.send("open", source="voice (Dad's iPhone)")
    assert cloud.rig.ctl.machine.source == "voice (Dad's iPhone)"
    assert cloud.reported()["source"] == "voice (Dad's iPhone)"


def test_command_older_than_ttl_is_dropped(cloud, caplog):
    cloud.online()
    with caplog.at_level(logging.WARNING):
        cloud.send("open", age=10.5)
    assert cloud.rig.relay.pulses == []
    assert cloud.rig.state == S.CLOSED
    [ack] = cloud.acks()
    assert (ack["ok"], ack["code"]) == (False, "expired")
    assert "dropped command c-open: expired" in caplog.text


def test_a_commands_own_shorter_ttl_counts(cloud):
    cloud.online()
    cloud.send("open", age=3, ttl=2)
    assert cloud.rig.relay.pulses == []
    assert cloud.acks()[-1]["code"] == "expired"


def test_a_longer_ttl_is_capped_at_the_max(cloud):
    cloud.online()
    cloud.send("open", age=15, ttl=600)
    assert cloud.rig.relay.pulses == []
    assert cloud.acks()[-1]["code"] == "expired"


def test_missing_ttl_means_the_max(cloud):
    cloud.online()
    cloud.mqtt.deliver(COMMANDS, {"id": "x", "intent": "open", "issued_at": cloud.now() - 9})
    cloud.rig.advance(0)
    assert len(cloud.rig.relay.pulses) == 1


def test_command_from_the_future_is_dropped(cloud):
    cloud.online()
    cloud.send("open", age=-5)
    assert cloud.rig.relay.pulses == []
    assert cloud.acks()[-1]["code"] == "future"


def test_small_clock_skew_is_allowed(cloud):
    cloud.online()
    cloud.send("open", age=-1.5)
    assert len(cloud.rig.relay.pulses) == 1


def test_millisecond_timestamp_is_rejected_with_a_hint(cloud):
    cloud.online()
    cloud.mqtt.deliver(
        COMMANDS, {"id": "ms", "intent": "open", "issued_at": cloud.now() * 1000, "ttl": 10}
    )
    cloud.rig.advance(0)
    assert cloud.rig.relay.pulses == []
    assert "milliseconds" in cloud.acks()[-1]["message"]


def test_duplicate_delivery_never_presses_twice(cloud):
    """QoS 1 can deliver twice. stop skips the press cooldown, so without the
    id check a duplicate stop would press again and restart the door."""
    cloud.online()
    rig = cloud.rig
    cloud.send("open")
    rig.advance(5)
    cloud.send("stop", id="stop-1")
    cloud.send("stop", id="stop-1")
    assert len(rig.relay.pulses) == 2  # open + one stop
    assert rig.state == S.PARTIAL
    assert [a["id"] for a in cloud.acks()] == ["c-open", "stop-1"]


def test_ids_are_forgotten_once_the_ttl_would_reject_them_anyway(cloud):
    cloud.online()
    cloud.send("open", id="same")
    cloud.rig.advance(TRAVEL + 60)
    cloud.send("close", id="same")
    assert cloud.rig.state == S.CLOSING
    assert len(cloud.link._seen) == 1


@pytest.mark.parametrize(
    "payload",
    [
        b"not json",
        b"\xff\xfe",
        b"[1, 2]",
        b'{"intent": "open", "issued_at": 1}',
        b'{"id": "has spaces", "intent": "open"}',
        b'{"id": "x", "intent": "jump", "issued_at": 1}',
        b'{"id": "x", "intent": "open", "issued_at": true}',
        b'{"id": "x", "intent": "open", "issued_at": "2026-12-09T10:00:00Z"}',
        b'{"id": "x", "intent": "open", "issued_at": NaN}',
        b'{"id": "x", "intent": "open", "issued_at": NOW, "ttl": 0}',
        b'{"id": "x", "intent": "open", "issued_at": NOW, "source": ""}',
        b'{"id": "x", "intent": "open", "issued_at": NOW, "pad": "' + b"a" * 3000 + b'"}',
    ],
)
def test_malformed_commands_never_press(cloud, payload):
    cloud.online()
    cloud.mqtt.deliver(COMMANDS, payload.replace(b"NOW", str(cloud.now()).encode()))
    cloud.rig.advance(0)
    assert cloud.rig.relay.pulses == []
    [ack] = cloud.acks()  # always answered, even when the id couldn't be read
    assert (ack["ok"], ack["code"]) == (False, "invalid")


def test_controller_rules_still_apply(cloud):
    cloud.online()
    cloud.send("close")  # already closed
    cloud.send("open", id="o1")
    cloud.send("open", id="o2")  # already opening
    cloud.send("press", id="p1")  # moving
    assert [(a["code"], a["ok"]) for a in cloud.acks()] == [
        ("noop", True),
        ("pressed", True),
        ("noop", True),
        ("refused", False),
    ]
    assert len(cloud.rig.relay.pulses) == 1


def test_old_warn_s_field_is_ignored(make_cloud):
    # Lambdas from before the pre-close beep was dropped still send warn_s: 0.
    cloud = make_cloud(start="open")
    cloud.online()
    cloud.send("close", warn_s=0)
    assert cloud.acks()[-1]["code"] == "pressed"
    assert len(cloud.rig.relay.pulses) == 1


# -- the shadow ---------------------------------------------------------------------------


def test_first_connect_reads_the_shadow_before_reporting(cloud):
    cloud.mqtt.connect()
    cloud.rig.advance(0)
    assert [t for t, _ in cloud.mqtt.published] == [f"{SHADOW}/get"]
    cloud.mqtt.deliver(f"{SHADOW}/get/rejected", {"code": 404})
    cloud.rig.advance(0)
    [update] = cloud.reports()
    assert update["state"]["desired"] is None  # clears any desired state
    reported = update["state"]["reported"]
    assert reported["state"] == "CLOSED"
    assert reported["state_since"] == pytest.approx(cloud.rig.ctl.machine.since, abs=0.001)
    assert reported["reeds"] == {"closed": True, "open": False}
    assert reported["hardware"] == "fake"


def test_restart_keeps_state_since_when_the_door_is_where_the_shadow_says(cloud):
    long_ago = cloud.now() - 3600
    cloud.online({"state": "CLOSED", "state_since": long_ago, "source": "app", "reason": "arrived"})
    m = cloud.rig.ctl.machine
    assert (m.state, m.since, m.source, m.reason) == (S.CLOSED, long_ago, "app", "arrived")
    assert cloud.reported()["state_since"] == pytest.approx(long_ago)
    assert cloud.rig.ctl.status()["state_since"] == long_ago


def test_restart_starts_fresh_when_the_door_moved(cloud):
    boot = cloud.rig.ctl.machine.since
    cloud.online({"state": "OPEN", "state_since": boot - 3600, "source": "app", "reason": "x"})
    assert cloud.rig.ctl.machine.since == boot
    assert cloud.reported()["state"] == "CLOSED"


def test_restart_starts_fresh_for_a_part_way_door(make_cloud):
    cloud = make_cloud(start="middle")
    boot = cloud.rig.ctl.machine.since
    cloud.online({"state": "UNKNOWN", "state_since": boot - 60, "source": "local", "reason": "x"})
    assert cloud.rig.ctl.machine.since == boot


def test_restored_since_must_be_in_the_past(cloud):
    boot = cloud.rig.ctl.machine.since
    cloud.online({"state": "CLOSED", "state_since": boot + 99, "source": "app", "reason": "x"})
    assert cloud.rig.ctl.machine.since == boot


def test_garbled_shadow_is_ignored(cloud):
    cloud.mqtt.connect()
    cloud.rig.advance(0)
    cloud.mqtt.deliver(f"{SHADOW}/get/accepted", {"state": {"desired": {"state": "OPEN"}}})
    cloud.rig.advance(0)
    assert cloud.reported()["state"] == "CLOSED"
    assert cloud.rig.relay.pulses == []


def test_no_shadow_reply_reports_after_a_timeout(cloud):
    cloud.mqtt.connect()
    cloud.rig.advance(GET_TIMEOUT_S - 0.1)
    assert cloud.reports() == []
    cloud.rig.advance(0.2)
    assert cloud.reported()["state"] == "CLOSED"
    # A late reply changes nothing.
    cloud.mqtt.deliver(f"{SHADOW}/get/accepted", {"state": {"reported": {"state": "CLOSED"}}})
    cloud.rig.advance(0)
    assert len(cloud.reports()) == 1


def test_moves_before_the_shadow_reply_are_held_then_reported(cloud):
    rig = cloud.rig
    cloud.mqtt.connect()
    rig.advance(0)
    rig.door.press()  # wall button
    rig.advance(1)
    assert rig.state == S.OPENING
    assert cloud.reports() == []
    cloud.mqtt.deliver(
        f"{SHADOW}/get/accepted",
        {
            "state": {
                "reported": {"state": "OPENING", "state_since": 1, "source": "a", "reason": "b"}
            }
        },
    )
    rig.advance(0)
    assert cloud.reported()["state"] == "OPENING"
    assert rig.ctl.machine.source == "local"


def test_every_transition_is_reported(cloud):
    cloud.online()
    cloud.send("open")
    cloud.rig.advance(TRAVEL + 1)
    states = [u["state"]["reported"]["state"] for u in cloud.reports()]
    assert states == ["CLOSED", "OPENING", "OPEN"]
    assert all("desired" not in u["state"] for u in cloud.reports()[1:])


def test_wall_button_moves_are_reported_as_local(cloud):
    cloud.online()
    cloud.rig.door.press()
    cloud.rig.advance(TRAVEL + 1)
    assert cloud.reported()["state"] == "OPEN"
    assert cloud.reported()["source"] == "local"


def test_offline_moves_are_reported_in_full_on_reconnect(cloud):
    rig = cloud.rig
    cloud.online()
    cloud.mqtt.drop()
    rig.advance(0)
    assert cloud.link.status()["connected"] is False
    n = len(cloud.reports())
    rig.door.press()
    rig.advance(TRAVEL + 1)
    assert len(cloud.reports()) == n  # nothing sent while offline
    cloud.mqtt.connect()
    rig.advance(0)
    assert cloud.reported()["state"] == "OPEN"
    assert cloud.reports()[-1]["state"]["desired"] is None
    assert [t for t, _ in cloud.mqtt.published].count(f"{SHADOW}/get") == 1


def test_heartbeat_re_reports(cloud):
    cloud.online()
    n = len(cloud.reports())
    cloud.rig.advance(cloud.rig.cfg.heartbeat_s + 0.1)
    assert len(cloud.reports()) == n + 1


def test_fault_clears_from_the_shadow_with_null(cloud):
    cloud.online()
    assert cloud.reported()["fault"] is None


# -- status, daemon wiring, config ------------------------------------------------------------


def test_status_shows_the_link(cloud):
    cloud.online()
    cloud.send("open", id="s1")
    status = cloud.rig.ctl.status()
    assert status["cloud"]["connected"] is True
    assert status["cloud"]["last_command"]["code"] == "pressed"
    text = format_status(status, now=cloud.now())
    assert "cloud: connected | last command open at" in text


def test_daemon_runs_without_the_cloud_when_not_configured(rig):
    assert daemon.start_cloud(rig.cfg, rig.ctl, rig.loop, rig.clock) is None
    assert "cloud" not in rig.ctl.status()


def test_daemon_carries_on_when_the_certificate_is_missing(tmp_path, make_rig, caplog):
    rig = make_rig(
        iot_endpoint="example-ats.iot.ca-central-1.amazonaws.com",
        iot_cert_file=str(tmp_path / "missing.crt"),
        iot_key_file=str(tmp_path / "missing.key"),
        iot_ca_file=str(tmp_path / "missing.pem"),
    )
    with caplog.at_level(logging.ERROR):
        assert daemon.start_cloud(rig.cfg, rig.ctl, rig.loop, rig.clock) is None
    assert "local control only" in caplog.text
    assert rig.cmd("open").code == "pressed"


@pytest.mark.parametrize(
    "bad", [{"command_max_ttl_s": 0.5}, {"command_max_ttl_s": 60}, {"heartbeat_s": 5}]
)
def test_cloud_settings_are_range_checked(bad):
    with pytest.raises(ValueError):
        Config(**bad)


def test_parse_command_directly():
    cmd = parse_command(b'{"id":"a","intent":"stop","issued_at":100}', 105, 10, 2)
    assert (cmd.intent, cmd.ttl, cmd.source) == ("stop", 10, "app")
    with pytest.raises(Rejected) as exc:
        parse_command(b'{"id":"a","intent":"stop","issued_at":100}', 111, 10, 2)
    assert (exc.value.code, exc.value.command_id) == ("expired", "a")


def test_connect_failures_are_logged_once_per_streak(cloud, caplog):
    with caplog.at_level(logging.WARNING):
        for _ in range(3):
            cloud.mqtt.on_connect_fail(cloud.mqtt, None)
        cloud.mqtt.connect()
        cloud.mqtt.on_connect_fail(cloud.mqtt, None)
    assert caplog.text.count("can't connect") == 2


# -- per-hop timings, health, the reversal pause (session 11) ---------------------------

TIMINGS = "garage/door-1/timings"


def test_open_publishes_every_hop_once_the_reed_lets_go(cloud):
    cloud.online()
    now = cloud.now()
    cloud.send("open", id="t-1", age=0.1, api_at=now - 0.15)
    assert cloud.mqtt.on(TIMINGS) == []  # still waiting for the door to move
    cloud.rig.advance(TRAVEL + 1)
    [t] = cloud.mqtt.on(TIMINGS)
    assert (t["id"], t["intent"]) == ("t-1", "open")
    assert t["lambda_ms"] == pytest.approx(50, abs=1)
    assert t["mqtt_ms"] == pytest.approx(100, abs=1)
    assert t["pi_ms"] >= 0
    assert 0 < t["motion_ms"] < 2000
    assert t["tap_to_motion_ms"] == pytest.approx(
        t["lambda_ms"] + t["mqtt_ms"] + t["pi_ms"] + t["motion_ms"], abs=1
    )
    assert t["tap_to_relay_ms"] <= t["tap_to_motion_ms"]


def test_stop_publishes_at_once_without_motion(cloud):
    cloud.online()
    cloud.send("open", id="t-1")
    cloud.rig.advance(5)
    cloud.send("stop", id="t-2", api_at=cloud.now() - 0.2)
    stop = [t for t in cloud.mqtt.on(TIMINGS) if t["id"] == "t-2"]
    assert len(stop) == 1
    assert "motion_ms" not in stop[0] and "tap_to_relay_ms" in stop[0]


def test_press_that_moves_nothing_still_reports_the_hops_it_has(cloud):
    cloud.online()
    cloud.rig.relay.on_release.clear()  # relay not wired
    cloud.send("open", id="t-1")
    cloud.rig.advance(10)
    [t] = cloud.mqtt.on(TIMINGS)
    assert "motion_ms" not in t and "mqtt_ms" in t
    assert "lambda_ms" not in t  # no api_at: e.g. sent from the IoT console


def test_noop_and_refused_commands_publish_no_timings(cloud):
    cloud.online()
    cloud.send("close", id="t-1")  # already closed
    assert cloud.mqtt.on(TIMINGS) == []


def test_nonsense_api_at_is_ignored():
    cmd = parse_command(b'{"id":"a","intent":"stop","issued_at":100,"api_at":5}', 100.1, 10, 2)
    assert cmd.api_at is None
    cmd = parse_command(b'{"id":"a","intent":"stop","issued_at":100,"api_at":99.9}', 100.1, 10, 2)
    assert cmd.api_at == pytest.approx(99.9)


def test_shadow_carries_health_and_the_pause(cloud):
    cloud.online()
    rep = cloud.reported()
    assert rep["close_paused"] is False
    assert rep["health"]["mqtt_connects"] == 1


def test_paused_close_is_acked_as_paused(make_cloud):
    cloud = make_cloud(start="open")
    cloud.online()
    cloud.send("close", id="c-1")
    cloud.rig.advance(6)
    cloud.rig.door.reverse()
    cloud.rig.advance(TRAVEL + 5)
    assert cloud.reported()["close_paused"] is True
    cloud.send("close", id="c-2", source="voice (Dad's iPhone)")
    ack = cloud.acks()[-1]
    assert (ack["id"], ack["ok"], ack["code"]) == ("c-2", False, "paused")
    assert len(cloud.rig.relay.pulses) == 1
    # The app (live camera) still closes it, and that clears the pause.
    cloud.send("close", id="c-3", source="app (Mom)")
    assert cloud.acks()[-1]["code"] == "pressed"
    assert len(cloud.rig.relay.pulses) == 2
    assert cloud.reported()["close_paused"] is False


def test_remote_close_waits_for_the_boot_shadow_check(make_cloud):
    cloud = make_cloud(start="open")
    cloud.mqtt.connect()  # subscribed, shadow get sent, no reply yet
    cloud.rig.advance(0)
    cloud.send("close", id="c-early", source="google (Abbo)")
    ack = cloud.acks()[-1]
    assert (ack["id"], ack["code"]) == ("c-early", "refused")
    assert cloud.rig.relay.pulses == []
    # The shadow says the door reversed: the pause comes back with it.
    cloud.mqtt.deliver(
        f"{SHADOW}/get/accepted",
        {
            "state": {
                "reported": {
                    "state": "OPEN",
                    "state_since": cloud.now() - 60,
                    "source": "local",
                    "reason": "reversal",
                }
            }
        },
    )
    cloud.rig.advance(0)
    cloud.send("close", id="c-later", source="google (Abbo)")
    assert cloud.acks()[-1]["code"] == "paused"


def test_app_close_does_not_wait_for_the_boot_shadow_check(make_cloud):
    cloud = make_cloud(start="open")
    cloud.mqtt.connect()  # no shadow reply yet
    cloud.rig.advance(0)
    cloud.send("close", id="c-app", source="app (Mom)")
    assert cloud.acks()[-1]["code"] == "pressed"


# -- v2: the motion check, camera health, the WAN log (session 13) ----------------------

WAN = "garage/door-1/wan"


class StubChecker:
    def __init__(self, result: str) -> None:
        self.result = result

    def check(self):
        from garaged.motion import Result

        return Result(self.result, ms=6.5, travel=0.88, lag_px=-2.5, gap_s=0.6)


def partial_cloud(make_cloud, result: str):
    c = make_cloud(start="middle")
    c.online()
    c.rig.advance(19)
    assert c.rig.state == S.PARTIAL
    c.rig.ctl.motion = StubChecker(result)
    return c


def test_confirm_motion_is_parsed_only_when_true():
    base = {"id": "c-1", "intent": "press", "issued_at": 100.0, "source": "app (Mom)"}
    for value, expected in ((True, True), ("yes", False), (1, False), (None, False)):
        msg = dict(base, confirm_motion=value) if value is not None else base
        cmd = parse_command(json.dumps(msg).encode(), 100.5, 10, 2)
        assert cmd.confirm_motion is expected


def test_moving_ack_then_confirmed_press(make_cloud):
    c = partial_cloud(make_cloud, "moving")
    c.send("press", id="p-1", source="app (Mom)")
    [ack] = c.acks()[-1:]
    assert (ack["code"], ack["ok"]) == ("moving", False)
    assert ack["motion_check"] == "moving" and ack["motion_check_ms"] == 6.5
    assert ack["motion"]["travel"] == 0.88
    [t] = c.mqtt.on(TIMINGS)
    assert t == {"id": "p-1", "intent": "press", "motion_check": "moving", "motion_check_ms": 6.5}
    assert c.rig.door.presses == 0

    c.send("press", id="p-2", source="app (Mom)", confirm_motion=True)
    ack = c.acks()[-1]
    assert ack["code"] == "pressed" and ack["motion_check"] == "skipped"
    assert "motion_check_ms" not in ack
    assert c.rig.door.presses == 1


def test_still_press_carries_the_check_into_timings(make_cloud):
    c = partial_cloud(make_cloud, "still")
    c.send("press", id="p-1", source="voice (x)", api_at=c.now() - 0.3)
    c.rig.advance(2)  # the door moves off
    [t] = c.mqtt.on(TIMINGS)
    assert t["motion_check"] == "still" and t["motion_check_ms"] == 6.5
    assert "pi_ms" in t


def test_voice_press_without_camera_is_refused(make_cloud):
    c = partial_cloud(make_cloud, "unavailable")
    c.send("press", id="p-1", source="voice (x)")
    assert c.acks()[-1]["code"] == "no_camera"


def test_health_has_camera_fps_and_restarts(make_cloud):
    c = make_cloud()
    c.rig.ctl.status_extras["camera"] = lambda: {
        "mode": "always_on",
        "running": True,
        "fps": 5.0,
        "restarts": 2,
    }
    c.online()
    health = c.reported()["health"]
    assert health["camera_fps"] == 5.0 and health["camera_restarts"] == 2


def wan_cloud(make_rig, router: bool = True):
    rig = make_rig()
    pings = []

    def check() -> bool:
        pings.append(1)
        return router

    link = CloudLink(
        rig.cfg,
        rig.ctl,
        rig.loop,
        rig.clock,
        client_factory=FakeMqtt,
        run_in_thread=lambda fn: fn(),
        router_check=check,
    )
    link.start()
    return rig, link, link.client, pings


def test_wan_outage_is_published_on_reconnect(make_rig):
    rig, link, mqtt, pings = wan_cloud(make_rig, router=True)
    mqtt.connect()
    rig.advance(0)
    mqtt.drop()
    rig.advance(95)  # pings at 1 s, 31 s, 61 s, 91 s
    assert len(pings) == 4
    assert mqtt.on(WAN) == []
    mqtt.connect()
    rig.advance(0)
    [rec] = mqtt.on(WAN)
    assert rec["down_s"] == pytest.approx(95, abs=0.5)
    assert (rec["pings"], rec["router_ok"], rec["restarted"]) == (4, 4, False)
    assert rec["reason"] == "Unspecified error"
    rig.advance(120)
    assert len(pings) == 4  # no pinging while connected
    mqtt.connect()
    rig.advance(0)
    assert len(mqtt.on(WAN)) == 1  # published once


def test_wan_router_down_too(make_rig):
    rig, link, mqtt, pings = wan_cloud(make_rig, router=False)
    mqtt.connect()
    rig.advance(0)
    mqtt.drop()
    rig.advance(40)
    mqtt.connect()
    rig.advance(0)
    [rec] = mqtt.on(WAN)
    assert rec["pings"] == 2 and rec["router_ok"] == 0


# -- moves (docs/maintenance.md) ---------------------------------------------------------

MOVES = "garage/door-1/moves"


def test_a_full_run_publishes_one_move(cloud):
    cloud.online()
    cloud.link.health.cpu_c = lambda: 31.2
    cloud.send("open", source="app (Safwan)")
    cloud.rig.advance(TRAVEL + 1)
    [move] = cloud.mqtt.on(MOVES)
    assert move["travel_s"] == pytest.approx(0.90 * TRAVEL, abs=0.01)
    assert (move["dir"], move["result"], move["cpu_c"]) == ("up", "arrived", 31.2)
    assert move["source"] == "app"  # the kind only: these records have no expiry
    assert move["at"] == pytest.approx(cloud.rig.ctl.machine.since, abs=0.001)


def test_a_move_from_part_way_counts_but_has_no_travel_time(cloud):
    cloud.online()
    cloud.send("open", id="c-1")
    cloud.rig.advance(5)
    cloud.send("stop", id="c-2")
    cloud.rig.advance(5)
    assert cloud.mqtt.on(MOVES) == []  # stopped part-way: not finished
    cloud.send("press", id="c-3", source="app (Safwan)")
    cloud.rig.advance(TRAVEL + 1)
    [move] = cloud.mqtt.on(MOVES)
    assert (move["dir"], move["result"]) == ("down", "arrived")
    assert "travel_s" not in move


def test_moves_are_published_offline_too_but_not_on_an_unset_clock(cloud):
    cloud.online()
    cloud.mqtt.drop()
    cloud.rig.advance(0)
    cloud.rig.cmd("open")
    cloud.rig.advance(TRAVEL + 1)
    assert len(cloud.mqtt.on(MOVES)) == 1  # paho holds it until it's connected
    cloud.rig.clock.is_synced = False
    cloud.rig.cmd("close")
    cloud.rig.advance(TRAVEL + 1)
    assert len(cloud.mqtt.on(MOVES)) == 1


@pytest.mark.parametrize(
    ("old", "new", "reason", "want"),
    [
        (S.OPENING, S.PARTIAL, "travel_timeout", ("up", "travel_timeout")),
        (S.CLOSING, S.PARTIAL, "travel_timeout", ("down", "travel_timeout")),
        (S.UNKNOWN, S.CLOSED, "arrived", ("down", "arrived")),
        (S.UNKNOWN, S.CLOSED, "boot", None),
        (S.CLOSING, S.OPEN, "reversal", None),
        (S.FAULT, S.CLOSED, "arrived", None),
        (S.CLOSED, S.OPENING, "pressed", None),
        (S.OPENING, S.PARTIAL, "stopped", None),
    ],
)
def test_what_counts_as_a_move(old, new, reason, want):
    move = move_record(Transition(old, new, "local", reason, 1.0))
    assert (move and (move["dir"], move["result"])) == want
