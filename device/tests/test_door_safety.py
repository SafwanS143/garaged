"""The door's rules, whatever happens in whatever order.

The other tests check one situation each. Here Hypothesis makes up whole
evenings: taps from the app, Siri and Google, some late, early, repeated or
"press anyway"; garagectl; the wall button; the photo eye; the camera and the
internet going away. After every step it looks at the relay and the simulated
door itself, not at what garaged says about them.

`HYPOTHESIS_PROFILE=long pytest tests/test_door_safety.py` tries thousands."""

from __future__ import annotations

from dataclasses import dataclass

import pytest
from hypothesis import HealthCheck, event, given, settings
from hypothesis import strategies as st
from test_cloud import Cloud

from garaged.controller import INTENTS, app_source
from garaged.fake import DOWN, UP, SimulatedDoor
from garaged.hardware import MAX_PULSE_S
from garaged.machine import MOVING, DoorState
from garaged.motion import Result as MotionResult

S = DoorState
PHONES = ("app (Mom)", "voice (Dad's iPhone)", "google (Abbo)")
AT_REST = {0.0: S.CLOSED, 1.0: S.OPEN}


@dataclass(frozen=True)
class Tap:
    intent: str
    source: str
    age: float  # seconds between the tap and the Pi getting it
    confirm: bool
    repeat: bool  # MQTT delivers the message a second time


taps = st.builds(
    Tap,
    st.sampled_from(INTENTS),
    st.sampled_from(PHONES),
    st.sampled_from([0.1, 0.1, 0.1, 3.0, 9.9, 10.1, 60.0, -4.0, -6.0]),
    st.booleans(),
    st.booleans(),
)
steps = st.one_of(
    taps,
    taps,
    st.tuples(st.just("cli"), st.sampled_from(INTENTS)),
    st.tuples(st.just("wait"), st.sampled_from([0.02, 0.3, 1.0, 3.0, 6.0, 14.0, 20.0])),
    st.tuples(st.just("wait"), st.floats(0.01, 15)),
    st.sampled_from([("wall",), ("photo eye",), ("camera", True), ("camera", False), ("net",)]),
)


# Where an evening begins, and how to get there. Most rules only matter in a
# few of these, and random steps alone seldom reach them.
WAIT_STILL = ("wait", 20.0)  # long enough for garaged to call it part-way
BEGIN = {
    "closed": ("closed", []),
    "open": ("open", []),
    "opening": ("closed", [("cli", "open"), ("wait", 4.0)]),
    "closing": ("open", [("cli", "close"), ("wait", 4.0)]),
    "part-way": ("middle", [WAIT_STILL]),
    "part-way, wall button just pressed": ("middle", [WAIT_STILL, ("wall",), ("wait", 0.3)]),
    "just reversed": ("open", [("cli", "close"), ("wait", 4.0), ("photo eye",), WAIT_STILL]),
}


class Evening:
    def __init__(self, rig) -> None:
        self.rig = rig
        self.link = Cloud(rig)
        self.link.online()
        self.door: SimulatedDoor = rig.door
        self.camera_works = True
        self.sent = 0
        self.presses: list[dict] = []  # each time the relay closed, and what the door was doing
        self.ctx: dict = {}
        rig.ctl.motion = self  # a camera that tells the truth, when it works
        on = rig.relay.on

        def watched_on() -> None:
            self.presses.append(self.ctx | {"at": rig.clock.monotonic(), **self.now()})
            on()

        rig.relay.on = watched_on

    def check(self) -> MotionResult:
        if not self.camera_works:
            return MotionResult("unavailable", reason="camera off")
        return MotionResult("moving" if self.door.moving else "still")

    def now(self) -> dict:
        return {
            "moving": self.door.moving,
            "position": self.door.position,
            "reed": self.rig.hw.closed_reed.is_active or self.rig.hw.open_reed.is_active,
            "state": self.rig.state,
            "paused": self.rig.ctl.close_paused,
            "camera": self.camera_works,
        }

    def step(self, s) -> None:
        before = len(self.presses)
        if isinstance(s, Tap):
            self.tap(s)
        elif s[0] == "cli":
            self.ctx = {"intent": s[1], "source": "cli", "remote": False, "confirm": False}
            self.rig.ctl.command(s[1], "cli")
        elif s[0] == "wait":
            self.rig.advance(s[1])
        elif s[0] == "wall":
            self.door.press()
        elif s[0] == "photo eye":
            self.door.reverse()
        elif s[0] == "camera":
            self.camera_works = s[1]
        elif s[0] == "net":
            self.link.mqtt.drop()
            self.rig.advance(1)
            self.link.mqtt.connect()
            self.rig.advance(0)
        new = self.presses[before:]
        if not (isinstance(s, Tap) or s[0] == "cli"):
            assert new == [], "garaged pressed the button without being asked"
        assert len(new) <= 1, "one tap, two presses"
        assert not self.rig.relay.is_on

    def tap(self, t: Tap) -> None:
        self.sent += 1
        self.ctx = {
            "intent": t.intent,
            "source": t.source,
            "remote": True,
            "confirm": t.confirm,
            "fresh": -5 <= t.age <= 10,
        }
        cid, acks, presses = f"c-{self.sent}", len(self.link.acks()), len(self.presses)
        issued = self.link.now() - t.age
        message = {
            "id": cid,
            "intent": t.intent,
            "issued_at": issued,
            "ttl": 10,
            "source": t.source,
            "confirm_motion": t.confirm,
        }
        for _ in range(1 + t.repeat):
            self.link.mqtt.deliver("garage/door-1/commands", message)
            self.rig.advance(0)
        [ack] = self.link.acks()[acks:]  # answered once, repeated or not
        assert ack["id"] == cid
        assert (ack["code"] == "pressed") == (len(self.presses) > presses)

    def check_press(self, p: dict, last: dict | None) -> None:
        """One press of the button, against docs/state-machine.md."""
        assert p.get("fresh", True), "acted on a message too old or from the future"
        stop, press = p["intent"] == "stop", p["intent"] == "press"
        app = app_source(p["source"])

        # Never while moving, unless asked to stop. The reeds can't see the
        # first moments of a move someone else started (the magnet is still at
        # the switch), nor one started part-way, where the camera decides.
        if p["moving"] and not stop and not p["reed"]:
            assert press and p["state"] in (S.PARTIAL, S.FAULT), "pressed a moving door"
            asked_a_person = app and (p["confirm"] or not p["camera"])
            assert asked_a_person or not p["remote"], "pressed though the camera saw it move"
        # By voice, nobody is looking: no camera, no press part-way.
        if p["remote"] and not app and p["state"] in (S.PARTIAL, S.FAULT):
            assert p["camera"], "pressed by voice without seeing the door"
        assert not (stop and p["state"] not in MOVING), "stop started the door"
        if p["paused"] and p["remote"] and not app:
            assert stop or p["intent"] == "open" or p["state"] in MOVING, "voice closed it again"
        if last is not None and not stop:
            assert p["at"] - last["at"] >= self.rig.cfg.press_cooldown_s, "pressed twice in a row"


def check_direction(e: Evening, p: dict) -> None:
    """From a door at rest at an end, open goes up and close goes down."""
    if not p["moving"] and p["position"] in AT_REST and p["intent"] in ("open", "close"):
        assert e.door.direction == (UP if p["intent"] == "open" else DOWN)


@pytest.mark.parametrize("begin", BEGIN)
def test_the_rules_hold_in_any_order(make_rig, begin):
    start, first = BEGIN[begin]

    @settings(suppress_health_check=[HealthCheck.function_scoped_fixture, HealthCheck.too_slow])
    @given(st.lists(steps, min_size=4, max_size=25))
    def evening(plan) -> None:
        rig = make_rig(start=start)
        e = Evening(rig)
        for s in first + plan:
            before = len(e.presses)
            e.step(s)
            for p in e.presses[before:]:
                e.check_press(p, e.presses[before - 1] if before else None)
                check_direction(e, p)
                event(f"pressed: {p['intent']} from {p['state']}")
        assert all(held <= MAX_PULSE_S for _, held in rig.relay.pulses)
        assert len(rig.relay.pulses) == len(e.presses)
        # Left alone, garaged always finds out where the door ended up.
        rig.advance(60)
        assert not e.door.moving
        if e.door.position in AT_REST:
            assert rig.state == AT_REST[e.door.position]
        elif not (rig.hw.closed_reed.is_active or rig.hw.open_reed.is_active):
            assert rig.state == S.PARTIAL

    evening()
