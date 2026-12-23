# Door state machine

How `garaged` works out what the door is doing. The code is
[device/garaged/machine.py](../device/garaged/machine.py) (pure logic) and
[device/garaged/controller.py](../device/garaged/controller.py) (commands, relay, debounce).

## What the Pi can actually see

Two reed switches: one active when the door is fully **closed**, one active when it is fully **open**. In between, neither is active. Nothing senses movement in the middle of travel, so:

- movement is inferred from which end the door left and when;
- a stop or reversal done with the wall button or a remote shows up only when the door next reaches an end, or when the 18.5 s travel watchdog fires.

Reed readings are debounced together: after any edge the daemon waits until both inputs have been quiet for 50 ms, then reads them. Every 60 s it re-reads both, in case an edge was missed.

## The opener (as tested on the real door)

A press while stopped starts the door. A press while **opening stops** it, and the next press sends it back down. A press while **closing reverses** it: the door goes back up to fully open (checked with the wall button on the installed opener, Dec 15). So it runs open -> stop -> close -> (reverse) -> open.

So the daemon never presses into a moving door unless the intent is `stop`. On this opener `stop` really stops only an opening door; during a close it sends the door back up, which is the safer outcome. The app labels it accordingly.

## States

| State | Meaning | Reeds |
|---|---|---|
| `CLOSED` | at the closed end | closed |
| `OPEN` | at the open end | open |
| `OPENING` / `CLOSING` | left one end, heading for the other | neither (or the start reed, for the first moment after our press) |
| `PARTIAL` | stopped part-way: by our `stop` (`stopped`), or moving more than 18.5 s without reaching an end (`travel_timeout`: the wall button stopped it, or it reached an end whose reed missed it) | neither |
| `UNKNOWN` | between the ends and can't tell if it's moving (just booted, or pressed with no known direction) | neither |
| `FAULT` | `both_reeds`: both active at once (wiring or sensor problem) | both |

Every state change records `state_since` (unix time), `source` and `reason`. An arrival after a full end-to-end run (`OPENING -> OPEN` or `CLOSING -> CLOSED`, reason `arrived`) also records `travel_s`, the seconds from one reed letting go to the other closing, whoever started it (before v0.10.0 our own runs counted from the end of the relay pulse; [maintenance.md](maintenance.md)). Runs that start part-way or after a reversal have none, so they don't skew the numbers. `garagectl log` lists them with min, median and max. `source` is the command's source (`app`, `voice`, `cli`) when the change follows one of our presses within 6 s; otherwise it is `local`, meaning the wall button, a remote, or a hand.

## Diagram

```mermaid
stateDiagram-v2
    [*] --> CLOSED: boot, closed reed
    [*] --> OPEN: boot, open reed
    [*] --> UNKNOWN: boot, no reed
    [*] --> FAULT: boot, both reeds

    CLOSED --> OPENING: our press / closed reed lets go (local)
    OPEN --> CLOSING: our press / open reed lets go (local)

    OPENING --> OPEN: open reed (arrived)
    CLOSING --> CLOSED: closed reed (arrived)
    CLOSING --> OPEN: open reed again (reversal: photo eye, obstruction)
    OPENING --> CLOSED: closed reed again (reversal)

    OPENING --> PARTIAL: our stop
    CLOSING --> OPENING: our stop (this opener reverses)
    OPENING --> CLOSED: our stop before the reed let go / no_motion after 4 s
    CLOSING --> OPEN: our stop before the reed let go / no_motion after 4 s

    PARTIAL --> CLOSING: our press, last travel was up
    PARTIAL --> OPENING: our press, last travel was down
    PARTIAL --> UNKNOWN: our press, direction unknown
    PARTIAL --> CLOSED: closed reed (local)
    PARTIAL --> OPEN: open reed (local)

    OPENING --> PARTIAL: 18.5 s, no arrival (travel_timeout)
    CLOSING --> PARTIAL: 18.5 s, no arrival (travel_timeout)
    FAULT --> CLOSED: closed reed
    FAULT --> OPEN: open reed

    UNKNOWN --> CLOSED: closed reed
    UNKNOWN --> OPEN: open reed
    UNKNOWN --> PARTIAL: 18.5 s, no reed

    note right of FAULT
        any state -> FAULT if both reeds are active;
        both -> neither gives UNKNOWN
    end note
```

A reversal by the photo eye, an obstruction or the wall button shows up as `CLOSING -> OPEN` (reason `reversal`). There is no `CLOSING -> OPENING` step for those, because nothing senses the moment the door turns around. Our own `stop` during a close is different: we know the opener sends the door back up, so it goes straight to `OPENING` (reason `reversed`), and a `press` is refused while it travels. `closing_press = "stop"` in the config is for an opener that stops instead.

**Voice close pauses after a reversal** (session 11). A `CLOSING -> OPEN` with reason `reversal` means something made the door go back up by itself: the photo eye, the opener's force sensing, or someone at the wall button. Someone should look before it closes again. The app has the live camera, so it can still close the door, behind a "Close the garage?" confirmation and a banner saying to check the camera. Siri, voice keys and Google Home can't see anything, so the Pi answers their `close` and `press` with `paused` (any source that isn't `app (<name>)`; `open` and `stop` still work), and they say why. A press from the app clears the pause, and so do any door move the reeds see that isn't ours (source `local`: wall button, remote, by hand) and a press with `garagectl` on the Pi. If the door reverses again, the pause comes back. The pause survives a garaged restart while the door is still where the reversal left it (the restored reason is still `reversal`). Tests: `test_reversal_pauses_voice_close` and the tests after it in `test_controller.py`.

A `travel_timeout` used to be a `FAULT`. Since session 7 it is `PARTIAL`: the usual cause is someone stopping the door with the wall button, which is not a fault, and the open-too-long alert counts `PARTIAL` time. A reed that keeps missing its magnet shows up as repeated `travel_timeout` reasons in `garagectl log` and the journal (logged as warnings).

## Commands

| Intent | CLOSED | OPEN | OPENING / CLOSING | PARTIAL / FAULT | UNKNOWN |
|---|---|---|---|---|---|
| `open` | press | no-op | no-op if opening, refused if closing | refused | refused |
| `close` | no-op | press | no-op if closing, refused if opening | refused | refused |
| `stop` | no-op | no-op | **press**: stops an opening door, sends a closing one back up | no-op | no-op |
| `press` | press | press | refused | press | refused |

- `press` is the raw button, for a part-way door. The app puts it behind a snapshot and a confirmation.
- After any press, `open` / `close` / `press` are refused for 3 s (`stop` never is).
- A relay pulse is 400 ms, capped at 500 ms whatever the config says, inside `try/finally` so the relay is released even if the pulse is interrupted. If the relay can't be switched off, the daemon exits and systemd's `ExecStopPost` forces GPIO17 low.

## Where each transition is tested

`tests/test_machine.py` (M) runs the state machine alone. `tests/test_controller.py` (C) runs the whole daemon logic against a simulated door with a fake clock.

| Transition | Tests |
|---|---|
| boot -> CLOSED / OPEN / UNKNOWN / FAULT | M `test_boot_state_comes_from_the_reeds` |
| CLOSED -> OPENING (ours) | M `test_press_when_closed_is_opening...`, C `test_open_presses_once...` |
| CLOSED -> OPENING (local) | M `test_wall_button_open_is_tracked_as_local`, C `test_wall_button_open_is_tracked_and_marked_local` |
| OPEN -> CLOSING (ours / local) | M `test_press_when_open_is_closing`, `test_wall_button_close...`, C `test_close_from_open` |
| OPENING -> OPEN, CLOSING -> CLOSED | M `test_press_when_*`, C `test_open_presses_once...`, `test_close_from_open` |
| CLOSING -> OPEN (reversal) | M `test_reversal_while_closing...`, C `test_reversal_while_closing_with_no_command` |
| OPENING -> CLOSED (reversal) | M `test_opening_that_ends_closed_is_a_reversal` |
| OPENING -> PARTIAL (stop) | M `test_stop_while_moving_is_partial...`, `test_stop_after_a_reversal_stops_it_part_way`, C `test_stop_while_moving_presses...` |
| CLOSING -> OPENING (our stop reverses) | M `test_stop_while_closing_reverses_on_this_opener`, C `test_stop_while_closing_reverses_the_door_back_up` |
| CLOSING -> PARTIAL (stop, `closing_press = "stop"`) | M `test_stop_while_closing_then_press_opens_on_an_opener_that_stops`, C `test_stop_while_closing_on_an_opener_that_stops` |
| OPENING -> CLOSED (stop before the reed let go) | M `test_stop_before_the_reed_lets_go_is_back_at_the_end` |
| OPENING -> CLOSED (no_motion) | M `test_press_that_does_not_move_the_door_reverts...`, C `test_press_that_moves_nothing_reverts` |
| PARTIAL -> CLOSING / OPENING (press) | M `test_stop_while_*`, C `test_part_way_refuses_open_and_close_but_allows_press` |
| PARTIAL -> UNKNOWN (press, no direction) | M `test_press_part_way_with_unknown_direction_is_unknown` |
| PARTIAL -> CLOSED / OPEN (local) | M `test_arrival_from_partial_with_no_press_is_local`, C `test_door_closed_by_hand_from_part_way` |
| OPENING / CLOSING -> PARTIAL (travel_timeout) | M `test_travel_watchdog_*`, C `test_travel_watchdog_part_way_when_the_door_never_arrives` |
| PARTIAL (travel_timeout) -> CLOSED / OPEN | M `test_travel_timeout_clears...`, C `test_travel_timeout_clears...` |
| PARTIAL (travel_timeout) -> CLOSING (press) | M `test_press_after_a_travel_timeout_goes_the_other_way` |
| FAULT -> CLOSED / OPEN | M `test_both_reeds_then_one_recovers` |
| any -> FAULT (both reeds), FAULT -> UNKNOWN | M `test_both_reeds_then_one_recovers`, `test_both_reeds_then_neither_is_unknown` |
| UNKNOWN -> CLOSED / OPEN | M `test_unknown_at_boot_resolves...`, C `test_boot_with_the_door_mid_travel` |
| UNKNOWN -> PARTIAL | M `test_unknown_at_boot_becomes_partial...`, C `test_boot_part_way_and_stopped_becomes_partial` |

## Known limits

- If the door is `PARTIAL` and someone starts it with the wall button, the daemon still says `PARTIAL` until it reaches an end. A `press` sent in that window would stop it. The app shows a snapshot before `press` for this reason. Planned for v2: before any press from `PARTIAL`, `FAULT` or `UNKNOWN`, compare two camera frames about 0.5 s apart and refuse if the door is moving.
- The opener **reverses** on a press while closing (checked Dec 15). Our `stop` during a close therefore shows `OPENING` (`reversed`) until the door is back up. The app should call the button "Stop" while opening and "Reverse" while closing.
- A stop with the wall button while opening isn't seen until the 18.5 s travel watchdog calls it `PARTIAL` (`travel_timeout`). Until then the daemon says `OPENING` and refuses `press`.

## The clock after a boot

The Pi has no RTC battery. At boot its clock reads the time it was saved at shutdown, often hours behind, until NTP sets it a few seconds later. garaged doesn't wait for NTP (it must work with no internet). Instead it watches for the wall clock stepping more than 2 s against the monotonic clock, and then moves `state_since`, the event log and its other timestamps by the same amount, logs a warning, and re-reports the shadow. A `state_since` restored from the shadow was written on a set clock, so it isn't moved; and before NTP has answered, restore doesn't compare the shadow's time with our boot time. Durations (travel times, timers) use the monotonic clock and are never affected. Commands that arrive before NTP has set the clock are rejected as coming from the future (tap again a few seconds later).
