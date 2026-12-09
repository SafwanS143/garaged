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

A press while stopped starts the door. A press while moving **stops** it. The next press sends it the **other way** from its last travel (open -> stop -> close -> stop -> open...).

So the daemon never presses into a moving door unless the intent is `stop`.

## States

| State | Meaning | Reeds |
|---|---|---|
| `CLOSED` | at the closed end | closed |
| `OPEN` | at the open end | open |
| `OPENING` / `CLOSING` | left one end, heading for the other | neither (or the start reed, for the first moment after our press) |
| `PARTIAL` | stopped part-way | neither |
| `UNKNOWN` | between the ends and can't tell if it's moving (just booted, or pressed with no known direction) | neither |
| `FAULT` | `travel_timeout`: moving more than 18.5 s without arriving. `both_reeds`: both active at once (wiring or sensor problem) | any |

Every state change records `state_since` (unix time), `source` and `reason`. `source` is the command's source (`app`, `voice`, `cli`) when the change follows one of our presses within 6 s; otherwise it is `local`, meaning the wall button, a remote, or a hand.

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
    CLOSING --> PARTIAL: our stop
    OPENING --> CLOSED: our stop before the reed let go / no_motion after 4 s
    CLOSING --> OPEN: our stop before the reed let go / no_motion after 4 s

    PARTIAL --> CLOSING: our press, last travel was up
    PARTIAL --> OPENING: our press, last travel was down
    PARTIAL --> UNKNOWN: our press, direction unknown
    PARTIAL --> CLOSED: closed reed (local)
    PARTIAL --> OPEN: open reed (local)

    OPENING --> FAULT: 18.5 s, no arrival
    CLOSING --> FAULT: 18.5 s, no arrival
    FAULT --> CLOSED: closed reed
    FAULT --> OPEN: open reed
    FAULT --> CLOSING: our press, last travel was up
    FAULT --> OPENING: our press, last travel was down

    UNKNOWN --> CLOSED: closed reed
    UNKNOWN --> OPEN: open reed
    UNKNOWN --> PARTIAL: 18.5 s, no reed

    note right of FAULT
        any state -> FAULT if both reeds are active;
        both -> neither gives UNKNOWN
    end note
```

A reversal while closing shows up as `CLOSING -> OPEN` (reason `reversal`). There is no `CLOSING -> OPENING` step, because nothing senses the moment the door turns around. Session 11 uses the `reversal` reason to suspend remote close.

## Commands

| Intent | CLOSED | OPEN | OPENING / CLOSING | PARTIAL / FAULT | UNKNOWN |
|---|---|---|---|---|---|
| `open` | press | no-op | no-op if opening, refused if closing | refused | refused |
| `close` | no-op | press (or beep 5 s, then press) | no-op if closing, refused if opening | refused | refused |
| `stop` | no-op | no-op (cancels a close warning) | **press** (stops the door) | no-op | no-op |
| `press` | press | press | refused | press | refused |

- `press` is the raw button, for a part-way door. The app puts it behind a snapshot and a confirmation.
- After any press, `open` / `close` / `press` are refused for 3 s (`stop` never is).
- A relay pulse is 400 ms, capped at 500 ms whatever the config says, inside `try/finally` so the relay is released even if the pulse is interrupted. If the relay can't be switched off, the daemon exits and systemd's `ExecStopPost` forces GPIO17 low.

### Pre-close warning

A `close` with `warn_s: 5` (the only values accepted are 0 and 5) beeps the buzzer for 5 s, 0.5 s on and 0.5 s off, then presses. The close is cancelled, with no press, by:
- `stop` or `open` during the beep;
- the door changing state during the beep (e.g. someone used the wall button).

A second `close` during the beep is a no-op, and `press` is refused.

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
| OPENING / CLOSING -> PARTIAL (stop) | M `test_stop_while_moving_is_partial...`, `test_stop_while_closing_then_press_opens`, C `test_stop_while_moving_presses...` |
| OPENING -> CLOSED (stop before the reed let go) | M `test_stop_before_the_reed_lets_go_is_back_at_the_end` |
| OPENING -> CLOSED (no_motion) | M `test_press_that_does_not_move_the_door_reverts...`, C `test_press_that_moves_nothing_reverts` |
| PARTIAL -> CLOSING / OPENING (press) | M `test_stop_while_*`, C `test_part_way_refuses_open_and_close_but_allows_press` |
| PARTIAL -> UNKNOWN (press, no direction) | M `test_press_part_way_with_unknown_direction_is_unknown` |
| PARTIAL -> CLOSED / OPEN (local) | M `test_arrival_from_partial_with_no_press_is_local`, C `test_door_closed_by_hand_from_part_way` |
| OPENING / CLOSING -> FAULT (travel) | M `test_travel_watchdog_*`, C `test_travel_watchdog_fault_when_the_door_never_arrives` |
| FAULT -> CLOSED / OPEN | M `test_fault_clears...`, `test_both_reeds_then_one_recovers`, C `test_travel_fault_clears...` |
| FAULT -> CLOSING (press) | M `test_press_from_travel_fault_goes_the_other_way` |
| any -> FAULT (both reeds), FAULT -> UNKNOWN | M `test_both_reeds_then_one_recovers`, `test_both_reeds_then_neither_is_unknown` |
| UNKNOWN -> CLOSED / OPEN | M `test_unknown_at_boot_resolves...`, C `test_boot_with_the_door_mid_travel` |
| UNKNOWN -> PARTIAL | M `test_unknown_at_boot_becomes_partial...`, C `test_boot_part_way_and_stopped_becomes_partial` |

## Known limits

- If the door is `PARTIAL` and someone starts it with the wall button, the daemon still says `PARTIAL` until it reaches an end. A `press` sent in that window would stop it. The app shows a snapshot before `press` for this reason. Planned for v2: before any press from `PARTIAL`, `FAULT` or `UNKNOWN`, compare two camera frames about 0.5 s apart and refuse if the door is moving.
- If the real opener **reverses** on a press while closing, instead of stopping, our `stop` shows `PARTIAL` and then `OPEN` when the door gets there. That's correct in the end; it gets checked on the real door in session 6.
