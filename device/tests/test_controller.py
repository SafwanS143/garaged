"""The controller on fake hardware: commands, the relay, debounce, the
simulated door."""

from __future__ import annotations

import pytest

from garaged.config import Config
from garaged.controller import RelayStuckError, app_source
from garaged.hardware import MAX_PULSE_S
from garaged.machine import DoorState

S = DoorState
TRAVEL = 13.2


# -- a normal open and close ---------------------------------------------------


def test_open_presses_once_for_400ms_and_tracks_the_door_to_open(rig):
    assert rig.state == S.CLOSED
    result = rig.cmd("open")
    assert (result.ok, result.code, result.state) == (True, "pressed", "OPENING")
    assert [d for _, d in rig.relay.pulses] == [pytest.approx(0.4)]
    assert not rig.relay.is_on
    rig.advance(TRAVEL + 1)
    assert rig.state == S.OPEN
    assert rig.path() == ["OPENING", "OPEN"]
    assert rig.ctl.machine.source == "app"
    assert len(rig.relay.pulses) == 1


def test_close_from_open(make_rig):
    rig = make_rig(start="open")
    assert rig.cmd("close", "voice").code == "pressed"
    rig.advance(TRAVEL + 1)
    assert rig.path() == ["CLOSING", "CLOSED"]
    assert rig.ctl.machine.source == "voice"


def test_status_reports_state_since_and_source(rig):
    rig.advance(30)
    rig.cmd("open")
    rig.advance(TRAVEL + 1)
    status = rig.ctl.status()
    assert status["state"] == "OPEN"
    assert status["source"] == "app"
    assert status["reeds"] == {"closed": False, "open": True}
    assert status["hardware"] == "fake"
    assert rig.ctl.machine.since == status["state_since"]


# -- intents, not toggles ------------------------------------------------------


def test_close_when_closed_does_nothing(rig):
    result = rig.cmd("close")
    assert (result.ok, result.code) == (True, "noop")
    assert rig.relay.pulses == []


def test_open_when_open_does_nothing(make_rig):
    rig = make_rig(start="open")
    assert rig.cmd("open").code == "noop"
    assert rig.relay.pulses == []


def test_open_while_opening_does_nothing(rig):
    rig.cmd("open")
    rig.advance(5)
    assert rig.cmd("open").code == "noop"
    assert len(rig.relay.pulses) == 1


def test_stop_when_not_moving_does_nothing(rig):
    assert rig.cmd("stop").code == "noop"
    assert rig.relay.pulses == []


def test_unknown_intent_is_rejected(rig):
    assert rig.cmd("toggle").code == "invalid"
    assert rig.relay.pulses == []


# -- never press while moving --------------------------------------------------


@pytest.mark.parametrize("intent", ["close", "press"])
def test_refuses_to_press_while_opening(rig, intent):
    rig.cmd("open")
    rig.advance(5)
    result = rig.cmd(intent)
    assert (result.ok, result.code) == (False, "refused")
    assert len(rig.relay.pulses) == 1
    rig.advance(TRAVEL)
    assert rig.state == S.OPEN  # the door was never interrupted


@pytest.mark.parametrize("intent", ["open", "press"])
def test_refuses_to_press_while_closing(make_rig, intent):
    rig = make_rig(start="open")
    rig.cmd("close")
    rig.advance(5)
    assert rig.cmd(intent).code == "refused"
    assert len(rig.relay.pulses) == 1


def test_refuses_while_a_wall_button_movement_is_in_progress(rig):
    rig.door.press()  # someone else opened it
    rig.advance(3)
    assert rig.state == S.OPENING
    assert rig.cmd("close").code == "refused"
    assert rig.relay.pulses == []


def test_stop_while_moving_presses_and_the_door_stops_part_way(rig):
    rig.cmd("open")
    rig.advance(5)
    result = rig.cmd("stop")
    assert (result.code, result.state) == ("pressed", "PARTIAL")
    assert not rig.door.moving
    rig.advance(60)
    assert rig.state == S.PARTIAL
    assert rig.path() == ["OPENING", "PARTIAL"]


def test_stop_while_closing_reverses_the_door_back_up(make_rig):
    rig = make_rig(start="open")
    rig.cmd("close")
    rig.advance(5)
    result = rig.cmd("stop")
    assert (result.code, result.state) == ("pressed", "OPENING")
    assert result.message == "reversing: the door goes back up"
    # While it goes back up, a press would hit a moving door: refused.
    rig.advance(3.5)
    assert rig.cmd("press").code == "refused"
    rig.advance(TRAVEL)
    assert rig.state == S.OPEN
    assert rig.path() == ["CLOSING", "OPENING", "OPEN"]
    assert len(rig.relay.pulses) == 2


def test_stop_while_closing_on_an_opener_that_stops(make_rig):
    rig = make_rig(start="open", closing_press="stop")
    rig.cmd("close")
    rig.advance(5)
    result = rig.cmd("stop")
    assert (result.code, result.state, result.message) == (
        "pressed",
        "PARTIAL",
        "stopping the door",
    )
    assert not rig.door.moving


def test_part_way_refuses_open_and_close_but_allows_press(rig):
    rig.cmd("open")
    rig.advance(5)
    rig.cmd("stop")
    rig.advance(5)
    assert rig.cmd("open").code == "refused"
    assert rig.cmd("close").code == "refused"
    result = rig.cmd("press")
    # Stopped on the way up, so the opener now closes it.
    assert (result.code, result.state) == ("pressed", "CLOSING")
    rig.advance(TRAVEL)
    assert rig.state == S.CLOSED
    assert rig.path() == ["OPENING", "PARTIAL", "CLOSING", "CLOSED"]


def test_press_cooldown(rig):
    rig.cmd("open")
    rig.advance(2)
    rig.cmd("stop")  # PARTIAL, pressed just now
    result = rig.cmd("press")
    assert result.code == "refused" and "moments ago" in result.message
    rig.advance(3)
    assert rig.cmd("press").code == "pressed"


# -- the relay pulse -----------------------------------------------------------


def test_relay_is_released_if_the_pulse_is_interrupted(rig):
    rig.clock.fail_next_sleep = KeyboardInterrupt()
    with pytest.raises(KeyboardInterrupt):
        rig.cmd("open")
    assert not rig.relay.is_on
    assert rig.state == S.CLOSED  # no press was recorded


def test_relay_that_will_not_switch_off_is_fatal(rig):
    def broken_off():
        raise OSError("gpio gone")

    rig.relay.off = broken_off
    with pytest.raises(RelayStuckError):
        rig.cmd("open")


def test_pulse_length_is_capped_in_config():
    with pytest.raises(ValueError):
        Config(pulse_s=MAX_PULSE_S + 0.1)
    with pytest.raises(ValueError):
        Config(pulse_s=2.0)


# -- reeds: debounce, resync, boot ---------------------------------------------


def test_reed_bounce_is_ignored(rig):
    reed = rig.hw.closed_reed
    for _ in range(5):  # contact chatter, each blip shorter than 50 ms
        reed.set(False)
        rig.advance(0.01)
        reed.set(True)
        rig.advance(0.01)
    rig.advance(1)
    assert rig.state == S.CLOSED
    assert rig.transitions == []


def test_bouncy_departure_gives_one_transition(rig):
    reed = rig.hw.closed_reed
    reed.set(False)
    rig.advance(0.01)
    reed.set(True)
    rig.advance(0.01)
    reed.set(False)  # settles open
    rig.advance(1)
    assert rig.path() == ["OPENING"]
    assert rig.ctl.machine.source == "local"


def test_change_is_seen_after_the_debounce_time(rig):
    rig.hw.closed_reed.set(False)
    rig.advance(0.04)
    assert rig.state == S.CLOSED
    rig.advance(0.02)
    assert rig.state == S.OPENING


def test_resync_catches_a_missed_edge(rig):
    rig.hw.closed_reed.set(False, notify=False)
    rig.hw.open_reed.set(True, notify=False)
    rig.advance(30)
    assert rig.state == S.CLOSED  # no edge, nothing seen yet
    rig.advance(31)
    assert rig.state == S.OPEN


def test_boot_with_the_door_mid_travel(make_rig):
    rig = make_rig(start="middle")
    # Make the pretend door already moving up when the daemon starts.
    rig.door.last_direction = -1
    rig.door.press()
    assert rig.state == S.UNKNOWN
    assert rig.cmd("press").code == "refused"  # might be moving
    rig.advance(TRAVEL / 2 + 0.5)
    assert rig.state == S.OPEN
    assert rig.path() == ["OPEN"]
    assert rig.ctl.machine.source == "local"


def test_boot_part_way_and_stopped_becomes_partial(make_rig):
    rig = make_rig(start="middle")
    rig.advance(18.4)
    assert rig.state == S.UNKNOWN
    rig.advance(0.5)
    assert rig.state == S.PARTIAL


# -- movement from the wall button, a remote or a hand --------------------------


def test_wall_button_open_is_tracked_and_marked_local(rig):
    rig.door.press()
    rig.advance(TRAVEL + 1)
    assert rig.path() == ["OPENING", "OPEN"]
    assert all(t.source == "local" for t in rig.transitions)
    assert rig.relay.pulses == []


def test_door_closed_by_hand_from_part_way(rig):
    rig.cmd("open")
    rig.advance(5)
    rig.cmd("stop")
    rig.advance(60)
    rig.door.set_position(0.0)
    rig.advance(1)
    assert rig.state == S.CLOSED
    assert rig.transitions[-1].source == "local"


# -- reversal and the travel watchdog ------------------------------------------


def test_reversal_while_closing_with_no_command(make_rig):
    rig = make_rig(start="open")
    rig.cmd("close")
    rig.advance(6)
    rig.door.reverse()  # photo eye
    rig.advance(TRAVEL)
    assert rig.state == S.OPEN
    assert rig.path() == ["CLOSING", "OPEN"]
    last = rig.transitions[-1]
    assert (last.reason, last.source) == ("reversal", "local")
    assert len(rig.relay.pulses) == 1  # we never pressed again


def test_travel_watchdog_part_way_when_the_door_never_arrives(rig):
    rig.cmd("open")
    rig.advance(5)
    rig.door.press()  # stopped with the wall button; we can't see it
    rig.advance(13)
    assert rig.state == S.OPENING
    rig.advance(1)  # 19 s after our press
    assert rig.state == S.PARTIAL
    status = rig.ctl.status()
    assert (status["reason"], status["fault"]) == ("travel_timeout", None)
    assert rig.cmd("close").code == "refused"


def test_travel_timeout_clears_when_the_door_reaches_an_end(rig):
    rig.cmd("open")
    rig.advance(5)
    rig.door.press()
    rig.advance(20)
    assert rig.state == S.PARTIAL
    rig.door.press()  # wall button again: the opener closes it
    rig.advance(TRAVEL)
    assert rig.state == S.CLOSED
    assert rig.ctl.status()["fault"] is None


def test_press_that_moves_nothing_reverts(rig):
    rig.relay.on_release.clear()  # relay not wired to the opener
    assert rig.cmd("open").code == "pressed"
    rig.advance(5)
    assert rig.state == S.CLOSED
    assert rig.transitions[-1].reason == "no_motion"


# -- snapshot ------------------------------------------------------------------


def test_snapshot_saves_a_jpeg_and_prunes_old_ones(make_rig, tmp_path):
    rig = make_rig(snapshot_keep=2)
    paths = []
    for _ in range(3):
        paths.append(rig.ctl.snapshot()["path"])
        rig.advance(1)
    files = sorted((tmp_path / "snaps").glob("*.jpg"))
    assert len(files) == 2
    assert files[0].read_bytes()[:2] == b"\xff\xd8"  # JPEG magic


def test_listeners_get_every_transition(rig):
    rig.cmd("open")
    rig.advance(TRAVEL + 1)
    assert [t.to_dict()["new"] for t in rig.transitions] == ["OPENING", "OPEN"]


# -- the wall clock and the event log -------------------------------------------


def test_clock_jump_after_boot_moves_timestamps_and_tells_listeners(rig):
    jumps = []
    rig.ctl.clock_listeners.append(lambda: jumps.append(1))
    boot = rig.ctl.machine.since
    started = rig.ctl.status()["started"]
    rig.advance(5)
    rig.clock.jump_wall(5 * 3600)  # NTP sets the clock
    rig.advance(0.3)
    status = rig.ctl.status()
    assert status["state_since"] == boot + 5 * 3600
    assert status["started"] == started + 5 * 3600
    assert rig.ctl.log()[0]["at"] == boot + 5 * 3600
    assert jumps == [1]


def test_small_clock_slew_is_left_alone(rig):
    boot = rig.ctl.machine.since
    rig.clock.jump_wall(0.5)
    rig.advance(1)
    assert rig.ctl.machine.since == boot


def test_log_lists_events_with_travel_times(rig):
    rig.cmd("open")
    rig.advance(TRAVEL + 1)
    events = rig.ctl.log()
    assert [(e["old"], e["new"], e["reason"]) for e in events] == [
        ("UNKNOWN", "CLOSED", "boot"),
        ("CLOSED", "OPENING", "pressed"),
        ("OPENING", "OPEN", "arrived"),
    ]
    # The sim's OPEN reed closes at 95% of travel, then 50 ms of debounce.
    assert events[-1]["travel_s"] == pytest.approx(0.95 * TRAVEL + 0.05, abs=0.01)


# -- reversal pause (session 11) -----------------------------------------------


def _reversed(make_rig):
    rig = make_rig(start="open")
    assert rig.ctl.command("close", "app (Mom)", remote=True).code == "pressed"
    rig.advance(6)
    rig.door.reverse()  # photo eye
    rig.advance(TRAVEL)
    assert rig.transitions[-1].reason == "reversal"
    rig.advance(5)  # past the press cooldown
    return rig


def test_reversal_pauses_voice_close(make_rig):
    rig = _reversed(make_rig)
    assert rig.ctl.close_paused
    assert rig.ctl.status()["close_paused"] is True
    for source in ("voice (Dad)", "google (Abbo)", "app", "cloud"):
        for intent in ("close", "press"):
            r = rig.ctl.command(intent, source, remote=True)
            assert (r.ok, r.code) == (False, "paused"), source
    assert len(rig.relay.pulses) == 1


def test_the_app_can_still_close_after_a_reversal_which_clears_the_pause(make_rig):
    # The app has the live camera, so the person can see what's under the door.
    rig = _reversed(make_rig)
    assert rig.ctl.command("close", "app (Mom)", remote=True).code == "pressed"
    assert not rig.ctl.close_paused
    rig.advance(TRAVEL + 1)
    assert rig.state == S.CLOSED
    assert rig.ctl.command("open", "voice (Dad)", remote=True).code == "pressed"


def test_a_second_reversal_after_an_app_close_pauses_again(make_rig):
    rig = _reversed(make_rig)
    rig.ctl.command("close", "app (Mom)", remote=True)
    rig.advance(6)
    rig.door.reverse()
    rig.advance(TRAVEL + 5)
    assert rig.ctl.close_paused
    assert rig.ctl.command("close", "voice (Dad)", remote=True).code == "paused"


def test_app_source_is_only_the_pwa():
    assert app_source("app (Mom)")
    for s in ("app", "voice (Dad's iPhone)", "google (Abbo)", "cli", "local", "app (Mom"):
        assert not app_source(s), s


def test_paused_door_can_still_be_closed_locally_which_clears_the_pause(make_rig):
    rig = _reversed(make_rig)
    rig.door.press()  # wall button
    rig.advance(1)
    assert not rig.ctl.close_paused
    rig.advance(TRAVEL)
    assert rig.state == S.CLOSED


def test_pi_cli_press_clears_the_pause(make_rig):
    rig = _reversed(make_rig)
    assert rig.ctl.command("close", "cli").code == "pressed"
    assert not rig.ctl.close_paused


def test_our_own_stop_while_closing_is_not_a_reversal(make_rig):
    rig = make_rig(start="open")
    rig.ctl.command("close", "app", remote=True)
    rig.advance(5)
    assert rig.ctl.command("stop", "app", remote=True).code == "pressed"
    rig.advance(TRAVEL)
    assert rig.state == S.OPEN
    assert not rig.ctl.close_paused


def test_restart_after_a_reversal_keeps_the_pause(make_rig):
    rig = make_rig(start="open")
    since = rig.clock.wall() - 100
    assert rig.ctl.restore("OPEN", since, "local", "reversal")
    assert rig.ctl.close_paused
    assert rig.ctl.command("close", "voice (Dad)", remote=True).code == "paused"


def test_restart_after_a_normal_open_is_not_paused(make_rig):
    rig = make_rig(start="open")
    assert rig.ctl.restore("OPEN", rig.clock.wall() - 100, "app", "arrived")
    assert not rig.ctl.close_paused


# -- motion confirmation (per-hop timings) --------------------------------------


def test_motion_listener_gets_the_time_the_reed_let_go(rig):
    seen = []
    rig.ctl.motion_listeners.append(seen.append)
    t0 = rig.clock.wall()
    rig.cmd("open")
    assert rig.ctl.pulse_at == pytest.approx(t0)
    rig.advance(TRAVEL + 1)
    assert len(seen) == 1
    # The sim's reed lets go shortly after the pulse; reported before debounce.
    assert t0 < seen[0] < t0 + 2


def test_no_motion_listener_for_wall_button_moves(rig):
    seen = []
    rig.ctl.motion_listeners.append(seen.append)
    rig.door.press()
    rig.advance(TRAVEL + 1)
    assert seen == []
