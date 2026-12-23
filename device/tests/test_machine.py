"""The state machine on its own: reed readings and presses in, states out."""

from __future__ import annotations

import pytest

from garaged.clock import FakeClock
from garaged.machine import DoorMachine, DoorState, Timing

S = DoorState


def machine(closed: bool, open_: bool) -> tuple[DoorMachine, FakeClock]:
    clock = FakeClock()
    return DoorMachine(Timing(), clock, closed, open_), clock


def moves(transitions) -> list[tuple[str, str, str]]:
    return [(t.new.value, t.source, t.reason) for t in transitions]


@pytest.mark.parametrize(
    "closed, open_, state",
    [
        (True, False, S.CLOSED),
        (False, True, S.OPEN),
        (False, False, S.UNKNOWN),
        (True, True, S.FAULT),
    ],
)
def test_boot_state_comes_from_the_reeds(closed, open_, state):
    m, _ = machine(closed, open_)
    assert m.state == state
    assert m.boot.new == state and m.boot.reason == "boot"
    assert m.source == "local"


def test_both_reeds_at_boot_is_a_sensor_fault():
    m, _ = machine(True, True)
    assert m.fault == "both_reeds"


# -- movement nobody told us about (wall button, remote, by hand) -------------


def test_wall_button_open_is_tracked_as_local():
    m, clock = machine(True, False)
    assert moves(m.reeds(False, False)) == [("OPENING", "local", "departed")]
    clock.sleep(13)
    assert moves(m.reeds(False, True)) == [("OPEN", "local", "arrived")]


def test_wall_button_close_is_tracked_as_local():
    m, clock = machine(False, True)
    assert moves(m.reeds(False, False)) == [("CLOSING", "local", "departed")]
    clock.sleep(13)
    assert moves(m.reeds(True, False)) == [("CLOSED", "local", "arrived")]


def test_same_reading_twice_changes_nothing():
    m, _ = machine(True, False)
    assert m.reeds(True, False) == []


# -- our presses ---------------------------------------------------------------


def test_press_when_closed_is_opening_at_once_and_the_reed_confirms_it():
    m, clock = machine(True, False)
    assert moves(m.pressed("app")) == [("OPENING", "app", "pressed")]
    clock.sleep(0.6)
    assert m.reeds(False, False) == []  # just confirms the movement
    clock.sleep(12.6)
    assert moves(m.reeds(False, True)) == [("OPEN", "app", "arrived")]


def test_press_when_open_is_closing():
    m, clock = machine(False, True)
    assert moves(m.pressed("voice")) == [("CLOSING", "voice", "pressed")]
    clock.sleep(0.6)
    m.reeds(False, False)
    clock.sleep(12.6)
    assert moves(m.reeds(True, False)) == [("CLOSED", "voice", "arrived")]


def test_press_that_does_not_move_the_door_reverts_after_the_start_timeout():
    m, clock = machine(True, False)
    m.pressed("app")
    clock.sleep(3.9)
    assert m.tick() == []
    clock.sleep(0.2)
    assert moves(m.tick()) == [("CLOSED", "app", "no_motion")]


def test_late_departure_after_no_motion_is_still_ours_within_the_window():
    m, clock = machine(True, False)
    m.pressed("app")
    clock.sleep(4.1)
    m.tick()  # -> CLOSED, no_motion
    clock.sleep(1.0)  # 5.1 s after the press, inside attribution_s (6 s)
    assert moves(m.reeds(False, False)) == [("OPENING", "app", "departed")]


def test_departure_long_after_our_press_is_local():
    m, clock = machine(True, False)
    m.pressed("app")
    clock.sleep(0.5)
    m.reeds(False, False)
    clock.sleep(13)
    m.reeds(False, True)  # OPEN, app
    clock.sleep(60)
    assert moves(m.reeds(False, False)) == [("CLOSING", "local", "departed")]


# -- stop, part-way, and the toggle --------------------------------------------


def test_stop_while_moving_is_partial_and_next_press_reverses():
    m, clock = machine(True, False)
    m.pressed("app")
    clock.sleep(0.6)
    m.reeds(False, False)
    clock.sleep(5)
    assert moves(m.pressed("app")) == [("PARTIAL", "app", "stopped")]
    clock.sleep(5)
    # Stopped while going up, so the next press sends it down.
    assert moves(m.pressed("app")) == [("CLOSING", "app", "pressed")]
    clock.sleep(6)
    assert moves(m.reeds(True, False)) == [("CLOSED", "app", "arrived")]


def test_stop_while_closing_reverses_on_this_opener():
    m, clock = machine(False, True)
    m.pressed("app")
    clock.sleep(0.6)
    m.reeds(False, False)
    clock.sleep(4)
    # A press while closing sends the door back up: it's moving, not stopped.
    assert moves(m.pressed("app")) == [("OPENING", "app", "reversed")]
    clock.sleep(4.6)
    (t,) = m.reeds(False, True)
    assert (t.new, t.source, t.reason) == (S.OPEN, "app", "arrived")
    assert t.travel_s is None  # not an end-to-end run


def test_stop_while_closing_then_press_opens_on_an_opener_that_stops():
    clock = FakeClock()
    m = DoorMachine(Timing(closing_press_reverses=False), clock, False, True)
    m.pressed("app")
    clock.sleep(0.6)
    m.reeds(False, False)
    clock.sleep(4)
    assert moves(m.pressed("app")) == [("PARTIAL", "app", "stopped")]
    clock.sleep(4)
    assert moves(m.pressed("app")) == [("OPENING", "app", "pressed")]


def test_stop_after_a_reversal_stops_it_part_way():
    m, clock = machine(False, True)
    m.pressed("app")
    clock.sleep(0.6)
    m.reeds(False, False)
    clock.sleep(4)
    m.pressed("app")  # reversed: OPENING
    clock.sleep(2)
    assert moves(m.pressed("app")) == [("PARTIAL", "app", "stopped")]


def test_stop_before_the_reed_lets_go_is_back_at_the_end():
    m, clock = machine(True, False)
    m.pressed("app")
    clock.sleep(0.3)  # the closed reed is still active
    assert moves(m.pressed("app")) == [("CLOSED", "app", "stopped")]


def test_press_part_way_with_unknown_direction_is_unknown():
    m, clock = machine(False, False)  # booted part-way: last direction unknown
    clock.sleep(19)
    assert moves(m.tick()) == [("PARTIAL", "local", "no_reed")]
    assert moves(m.pressed("app")) == [("UNKNOWN", "app", "pressed")]
    clock.sleep(10)
    assert moves(m.reeds(False, True)) == [("OPEN", "local", "arrived")]


def test_arrival_from_partial_with_no_press_is_local():
    m, clock = machine(True, False)
    m.pressed("app")
    clock.sleep(0.6)
    m.reeds(False, False)
    clock.sleep(5)
    m.pressed("app")  # PARTIAL
    clock.sleep(30)  # then someone used the wall button
    assert moves(m.reeds(True, False)) == [("CLOSED", "local", "arrived")]


# -- travel watchdog and faults ------------------------------------------------


def test_travel_watchdog_calls_it_part_way():
    # Stopped by the wall button (or at an end whose reed missed it): no fault,
    # the door is just somewhere we can't see.
    m, clock = machine(True, False)
    m.reeds(False, False)  # wall button: OPENING
    clock.sleep(18.4)
    assert m.tick() == []
    clock.sleep(0.2)
    assert moves(m.tick()) == [("PARTIAL", "local", "travel_timeout")]
    assert m.fault is None


def test_travel_watchdog_counts_from_our_press():
    m, clock = machine(False, True)
    m.pressed("app")
    clock.sleep(0.6)
    m.reeds(False, False)
    clock.sleep(18.0)  # 18.6 s since the press
    assert moves(m.tick()) == [("PARTIAL", "app", "travel_timeout")]


def test_travel_timeout_clears_when_the_door_reaches_an_end():
    m, clock = machine(True, False)
    m.reeds(False, False)
    clock.sleep(19)
    m.tick()
    clock.sleep(5)
    assert moves(m.reeds(False, True)) == [("OPEN", "local", "arrived")]
    assert m.fault is None


def test_press_after_a_travel_timeout_goes_the_other_way():
    m, clock = machine(True, False)
    m.reeds(False, False)  # opening
    clock.sleep(19)
    m.tick()  # PARTIAL
    assert moves(m.pressed("app")) == [("CLOSING", "app", "pressed")]


def test_both_reeds_then_one_recovers():
    m, _ = machine(True, False)
    assert moves(m.reeds(True, True)) == [("FAULT", "local", "both_reeds")]
    assert moves(m.reeds(True, False)) == [("CLOSED", "local", "arrived")]
    assert m.fault is None


def test_both_reeds_then_neither_is_unknown():
    m, _ = machine(True, True)
    assert moves(m.reeds(False, False)) == [("UNKNOWN", "local", "reeds_lost")]


# -- reversals -----------------------------------------------------------------


def test_reversal_while_closing_is_seen_as_closing_then_open():
    m, clock = machine(False, True)
    m.pressed("app")
    clock.sleep(0.6)
    m.reeds(False, False)
    clock.sleep(8)  # photo eye trips; the opener sends it back up
    clock.sleep(8)
    assert moves(m.reeds(False, True)) == [("OPEN", "local", "reversal")]


def test_opening_that_ends_closed_is_a_reversal():
    m, clock = machine(True, False)
    m.reeds(False, False)  # wall button: opening
    clock.sleep(10)  # stopped and sent back down with the wall button
    assert moves(m.reeds(True, False)) == [("CLOSED", "local", "reversal")]


# -- unknown at boot -----------------------------------------------------------


def test_unknown_at_boot_becomes_partial_after_the_travel_timeout():
    m, clock = machine(False, False)
    clock.sleep(18.4)
    assert m.tick() == []
    clock.sleep(0.2)
    assert moves(m.tick()) == [("PARTIAL", "local", "no_reed")]


def test_unknown_at_boot_resolves_when_a_reed_activates():
    m, clock = machine(False, False)
    clock.sleep(6)
    assert moves(m.reeds(True, False)) == [("CLOSED", "local", "arrived")]


def test_state_since_is_wall_time_of_the_change():
    m, clock = machine(True, False)
    clock.sleep(100)
    m.reeds(False, False)
    assert m.since == clock.wall()


# -- travel times and the wall clock ------------------------------------------


def test_arrival_carries_the_travel_time():
    m, clock = machine(True, False)
    m.pressed("app")
    clock.sleep(0.4)
    m.reeds(False, False)
    clock.sleep(12.5)
    (t,) = m.reeds(False, True)
    assert t.travel_s == pytest.approx(12.5)  # from the reed letting go, not our press
    assert t.to_dict()["travel_s"] == 12.5


def test_travel_time_is_the_same_whoever_started_it():
    """Our relay pulse holds the loop up for 0.4 s, so the edge of a closing
    door (0.16 s after the press) is only looked at later. `at` is when it
    really came, so app and wall-button runs measure the same thing."""
    ours, clock = machine(False, True)
    t0 = clock.monotonic()
    clock.sleep(0.4)
    ours.pressed("app")
    clock.sleep(0.05)
    ours.reeds(False, False, at=t0 + 0.16)
    clock.sleep(12.26)
    (a,) = ours.reeds(True, False, at=t0 + 12.66)

    wall, clock = machine(False, True)
    t0 = clock.monotonic()
    clock.sleep(0.05)
    wall.reeds(False, False, at=t0)
    clock.sleep(12.5)
    (b,) = wall.reeds(True, False, at=t0 + 12.5)
    assert a.travel_s == pytest.approx(b.travel_s) == pytest.approx(12.5)


def test_reversal_and_stop_carry_no_travel_time():
    m, clock = machine(False, True)
    m.reeds(False, False)
    clock.sleep(5)
    (t,) = m.reeds(False, True)  # back where it started: reversal
    assert t.reason == "reversal" and t.travel_s is None


def test_clock_jump_moves_our_since():
    m, clock = machine(True, False)
    boot = m.since
    m.clock_jumped(5 * 3600)
    assert m.since == boot + 5 * 3600
    assert m.boot.at == boot + 5 * 3600


def test_clock_jump_leaves_a_restored_since_alone():
    m, clock = machine(True, False)
    clock.is_synced = False
    real_since = m.since + 4 * 3600  # the shadow's, on a clock that was right
    assert m.restore("CLOSED", real_since, "app", "arrived")
    m.clock_jumped(5 * 3600)
    assert m.since == real_since


def test_restore_checks_since_only_once_the_clock_is_set():
    m, clock = machine(True, False)
    assert not m.restore("CLOSED", m.since + 60, "app", "arrived")  # synced: from the future
    clock.is_synced = False
    assert m.restore("CLOSED", m.since + 60, "app", "arrived")


def test_run_from_part_way_has_no_travel_time():
    m, clock = machine(True, False)
    m.pressed("app")
    clock.sleep(0.4)
    m.reeds(False, False)
    clock.sleep(8)
    m.pressed("app")  # stopped part-way up
    clock.sleep(5)
    m.pressed("app")  # back down
    clock.sleep(8)
    (t,) = m.reeds(True, False)
    assert (t.reason, t.travel_s) == ("arrived", None)


def test_wall_button_run_has_a_travel_time():
    m, clock = machine(False, True)
    m.reeds(False, False)
    clock.sleep(12.4)
    (t,) = m.reeds(True, False)
    assert t.travel_s == pytest.approx(12.4)
