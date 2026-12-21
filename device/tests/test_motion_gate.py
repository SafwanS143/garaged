"""The motion check before a blind press (docs/v2.md, section 1)."""

from __future__ import annotations

import pytest

from garaged.machine import DoorState
from garaged.motion import Result


class StubChecker:
    def __init__(self, result: str = "still", reason: str = "") -> None:
        self.result = result
        self.reason = reason
        self.calls = 0

    def check(self) -> Result:
        self.calls += 1
        return Result(self.result, ms=4.2, travel=0.9, lag_px=-3.0, reason=self.reason)


@pytest.fixture
def partial(make_rig):
    """A door stopped part-way (booted between the reeds, then the 18.5 s watchdog)."""

    def make(result: str = "still", reason: str = "", **cfg):
        rig = make_rig(start="middle", **cfg)
        rig.advance(19)
        assert rig.state == DoorState.PARTIAL
        rig.ctl.motion = StubChecker(result, reason)
        return rig

    return make


def press(rig, source: str, remote: bool = True, confirm: bool = False):
    return rig.ctl.command("press", source, remote=remote, confirm_motion=confirm)


def test_still_door_presses(partial):
    rig = partial("still")
    r = press(rig, "app (Mom)")
    assert r.code == "pressed" and rig.door.presses == 1
    assert r.motion["result"] == "still" and r.motion["ms"] == 4.2


def test_moving_door_asks_the_app_first(partial):
    rig = partial("moving")
    r = press(rig, "app (Mom)")
    assert (r.ok, r.code) == (False, "moving")
    assert rig.door.presses == 0
    # "Press anyway": the app sends it again with confirm_motion.
    r = press(rig, "app (Mom)", confirm=True)
    assert r.code == "pressed" and rig.door.presses == 1
    assert r.motion == {"result": "skipped"}
    assert rig.ctl.motion.calls == 1  # not checked the second time


def test_voice_is_refused_when_moving_and_cant_confirm(partial):
    rig = partial("moving")
    for confirm in (False, True):
        r = press(rig, "voice (Safwan's iPhone)", confirm=confirm)
        assert r.code == "moving"
    assert rig.door.presses == 0


def test_google_is_refused_when_moving(partial):
    rig = partial("moving")
    assert press(rig, "google (Abbo)").code == "moving"


def test_camera_unavailable_app_presses_and_says_so(partial):
    rig = partial("unavailable", "no recent frames")
    r = press(rig, "app (Mom)")
    assert r.code == "pressed" and "couldn't check the camera" in r.message
    assert rig.door.presses == 1


def test_camera_unavailable_voice_is_refused(partial):
    # Decision D1: a press by voice needs the camera.
    rig = partial("unavailable", "camera off")
    r = press(rig, "voice (Safwan's iPhone)")
    assert (r.ok, r.code) == (False, "no_camera")
    assert rig.door.presses == 0


def test_garagectl_on_the_pi_presses_whatever_the_camera_says(partial):
    for result in ("moving", "unavailable"):
        rig = partial(result)
        r = press(rig, "cli", remote=False)
        assert r.code == "pressed" and r.motion["result"] == result
        assert rig.door.presses == 1


def test_no_check_at_an_end(make_rig):
    rig = make_rig(start="closed")
    rig.ctl.motion = StubChecker("moving")
    r = press(rig, "voice (x)")
    assert r.code == "pressed" and r.motion is None
    assert rig.ctl.motion.calls == 0


def test_switched_off_presses_like_v1(partial):
    rig = partial("moving", motion_check=False)
    r = press(rig, "voice (x)")
    assert r.code == "pressed" and r.motion is None


def test_unknown_still_refuses_press(make_rig):
    rig = make_rig(start="middle")
    rig.ctl.motion = StubChecker("still")
    assert rig.state == DoorState.UNKNOWN
    assert press(rig, "app (Mom)").code == "refused"
    assert rig.ctl.motion.calls == 0


def test_status_and_result_dict_carry_the_check(partial):
    rig = partial("moving")
    d = press(rig, "app (Mom)").to_dict()
    assert d["code"] == "moving" and d["motion"]["travel"] == 0.9
