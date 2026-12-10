"""The door state machine.

Pure logic: it is told the (debounced) reed readings, our own presses and the
time, and works out what the door is doing. It never touches hardware, so every
transition can be tested with a fake clock. See docs/state-machine.md.

What it can know: the reeds only say "at the closed end", "at the open end",
or "somewhere in between". Movement in between is inferred from which end the
door left and when, so a stop or reversal done with the wall button or a remote
is only seen when the door next reaches an end (or the travel watchdog fires).
"""

from __future__ import annotations

from dataclasses import dataclass
from enum import StrEnum

from .clock import Clock


class DoorState(StrEnum):
    CLOSED = "CLOSED"
    OPENING = "OPENING"
    OPEN = "OPEN"
    CLOSING = "CLOSING"
    PARTIAL = "PARTIAL"  # stopped part-way
    UNKNOWN = "UNKNOWN"  # between the reeds, can't tell if moving (e.g. just booted)
    FAULT = "FAULT"  # something's wrong: see DoorMachine.fault


MOVING = frozenset({DoorState.OPENING, DoorState.CLOSING})

LOCAL = "local"  # moved by the wall button, a remote, or by hand


@dataclass(frozen=True)
class Timing:
    travel_timeout_s: float = 18.5  # measured travel ~13.0-13.4 s, plus margin
    start_timeout_s: float = 4.0  # after our press, the reed must let go within this
    attribution_s: float = 6.0  # movement this soon after our press is ours


@dataclass(frozen=True)
class Transition:
    old: DoorState
    new: DoorState
    source: str
    reason: str
    at: float  # unix time

    def to_dict(self) -> dict:
        return {
            "old": self.old.value,
            "new": self.new.value,
            "source": self.source,
            "reason": self.reason,
            "at": self.at,
        }


class DoorMachine:
    def __init__(self, timing: Timing, clock: Clock, closed: bool, open_: bool) -> None:
        self.timing = timing
        self._clock = clock
        self.closed = closed  # last debounced reed readings
        self.open = open_
        self.state = DoorState.UNKNOWN
        self.source = LOCAL
        self.reason = "boot"
        self.since = clock.wall()  # unix time the state began (state_since)
        self._since_mono = clock.monotonic()
        self.fault: str | None = None
        self.last_dir: str | None = None  # "up" / "down": direction of the last known travel
        self.departed = True  # False until the reed we started from lets go
        self._moving_since = self._since_mono
        self._last_press: tuple[float, str] | None = None  # (monotonic, source)

        if closed and open_:
            self.fault = "both_reeds"
            self._to(DoorState.FAULT, LOCAL, "boot")
        elif closed:
            self.last_dir = "down"
            self._to(DoorState.CLOSED, LOCAL, "boot")
        elif open_:
            self.last_dir = "up"
            self._to(DoorState.OPEN, LOCAL, "boot")
        self.boot = Transition(DoorState.UNKNOWN, self.state, LOCAL, "boot", self.since)

    # -- inputs -----------------------------------------------------------------

    def reeds(self, closed: bool, open_: bool) -> list[Transition]:
        """New debounced reed readings."""
        prev = (self.closed, self.open)
        if (closed, open_) == prev:
            return []
        self.closed, self.open = closed, open_
        if closed and open_:
            self.fault = "both_reeds"
            return self._to(DoorState.FAULT, LOCAL, "both_reeds")
        if closed:
            return self._arrive(DoorState.CLOSED)
        if open_:
            return self._arrive(DoorState.OPEN)
        # Neither reed: the door has left an end.
        if prev == (True, False):
            return self._depart(DoorState.OPENING, "up")
        if prev == (False, True):
            return self._depart(DoorState.CLOSING, "down")
        # Both were active (a fault) and now neither is.
        return self._to(DoorState.UNKNOWN, LOCAL, "reeds_lost")

    def pressed(self, source: str) -> list[Transition]:
        """We just pulsed the relay. The caller has already checked it was allowed."""
        now = self._clock.monotonic()
        self._last_press = (now, source)
        s = self.state
        if s == DoorState.CLOSED:
            return self._start(DoorState.OPENING, source, departed=False)
        if s == DoorState.OPEN:
            return self._start(DoorState.CLOSING, source, departed=False)
        if s in MOVING:
            # A press during travel stops the door.
            if not self.departed:
                # Stopped before its reed let go: it's still at the end it started from.
                back = DoorState.CLOSED if s == DoorState.OPENING else DoorState.OPEN
                return self._to(back, source, "stopped")
            return self._to(DoorState.PARTIAL, source, "stopped")
        if s in (DoorState.PARTIAL, DoorState.FAULT) and not (self.closed or self.open):
            # Stopped part-way: the opener goes the other way from its last travel.
            if self.last_dir == "up":
                return self._start(DoorState.CLOSING, source, departed=True)
            if self.last_dir == "down":
                return self._start(DoorState.OPENING, source, departed=True)
        # No idea which way it will go: UNKNOWN until a reed says where it ended up.
        self._since_mono = now
        return self._to(DoorState.UNKNOWN, source, "pressed")

    def restore(self, state: str, since: float, source: str, reason: str) -> bool:
        """After a restart, carry on the state the shadow last reported, so a
        restart doesn't reset the open-too-long clock. Only for a door resting
        at an end whose reed agrees, and only before anything else happened."""
        if self.state not in (DoorState.CLOSED, DoorState.OPEN) or state != self.state.value:
            return False
        if self.reason != "boot" or not since <= self.since:
            return False
        self.since = since
        self.source = source
        self.reason = reason
        return True

    def tick(self) -> list[Transition]:
        """Check the timers. Call often (the controller does it every 250 ms)."""
        now = self._clock.monotonic()
        s = self.state
        if s in MOVING:
            if not self.departed and now - self._moving_since >= self.timing.start_timeout_s:
                # Our press didn't move it (opener unplugged, relay not wired...).
                back = DoorState.CLOSED if s == DoorState.OPENING else DoorState.OPEN
                self.departed = True
                return self._to(back, self.source, "no_motion")
            if now - self._moving_since >= self.timing.travel_timeout_s:
                self.fault = "travel_timeout"
                return self._to(DoorState.FAULT, self.source, "travel_timeout")
        elif (
            s == DoorState.UNKNOWN
            and not (self.closed or self.open)
            and now - self._since_mono >= self.timing.travel_timeout_s
        ):
            # Long enough that it can't still be moving: it's part-way.
            return self._to(DoorState.PARTIAL, LOCAL, "no_reed")
        return []

    # -- helpers ----------------------------------------------------------------

    def _start(self, moving: DoorState, source: str, *, departed: bool) -> list[Transition]:
        self.departed = departed
        self.last_dir = "up" if moving == DoorState.OPENING else "down"
        self._moving_since = self._clock.monotonic()
        return self._to(moving, source, "pressed")

    def _depart(self, moving: DoorState, direction: str) -> list[Transition]:
        if self.state == moving and not self.departed:
            # Our own press, now confirmed by the reed letting go.
            self.departed = True
            return []
        self.departed = True
        self.last_dir = direction
        self._moving_since = self._clock.monotonic()
        return self._to(moving, self._recent_press_source() or LOCAL, "departed")

    def _arrive(self, target: DoorState) -> list[Transition]:
        heading = DoorState.OPENING if target == DoorState.OPEN else DoorState.CLOSING
        self.last_dir = "up" if target == DoorState.OPEN else "down"
        self.departed = True
        if self.state == heading:
            return self._to(target, self.source, "arrived")
        if self.state in MOVING:
            # Reached the end it came from without getting to the other one:
            # photo eye, obstruction, or someone stopped and reversed it.
            return self._to(target, self._recent_press_source() or LOCAL, "reversal")
        return self._to(target, self._recent_press_source() or LOCAL, "arrived")

    def _recent_press_source(self) -> str | None:
        if self._last_press is None:
            return None
        at, source = self._last_press
        if self._clock.monotonic() - at <= self.timing.attribution_s:
            return source
        return None

    def _to(self, new: DoorState, source: str, reason: str) -> list[Transition]:
        old = self.state
        if new == old:
            return []
        self.state = new
        self.source = source
        self.reason = reason
        self.since = self._clock.wall()
        self._since_mono = self._clock.monotonic()
        if new != DoorState.FAULT:
            self.fault = None
        return [Transition(old, new, source, reason, self.since)]
