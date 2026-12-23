"""The door state machine.

Pure logic: it is told the (debounced) reed readings, our own presses and the
time, and works out what the door is doing. It never touches hardware, so every
transition can be tested with a fake clock. See docs/state-machine.md.

What it can know: the reeds only say "at the closed end", "at the open end",
or "somewhere in between". Movement in between is inferred from which end the
door left and when, so a stop or reversal done with the wall button or a remote
is only seen when the door next reaches an end (or the travel watchdog fires).

The opener (checked on the installed door): a press while opening stops it, a
press while closing reverses it back up. `Timing.closing_press_reverses`.
"""

from __future__ import annotations

from dataclasses import dataclass, replace
from enum import StrEnum

from .clock import Clock


class DoorState(StrEnum):
    CLOSED = "CLOSED"
    OPENING = "OPENING"
    OPEN = "OPEN"
    CLOSING = "CLOSING"
    PARTIAL = "PARTIAL"  # stopped part-way (or stopped where no reed could see it)
    UNKNOWN = "UNKNOWN"  # between the reeds, can't tell if moving (e.g. just booted)
    FAULT = "FAULT"  # something's wrong: see DoorMachine.fault


MOVING = frozenset({DoorState.OPENING, DoorState.CLOSING})

LOCAL = "local"  # moved by the wall button, a remote, or by hand


@dataclass(frozen=True)
class Timing:
    # Installed door, Dec 15: 12.3-13.0 s a run. The rest is room for a slow
    # run in the cold (stiff grease) before we call it stopped part-way.
    travel_timeout_s: float = 18.5
    start_timeout_s: float = 4.0  # after our press, the reed must let go within this
    attribution_s: float = 6.0  # movement this soon after our press is ours
    closing_press_reverses: bool = True  # this opener: a press while closing sends it back up


@dataclass(frozen=True)
class Transition:
    old: DoorState
    new: DoorState
    source: str
    reason: str
    at: float  # unix time
    # On arrival after a full end-to-end run: seconds from one reed letting go
    # to the other one closing, whoever started it (docs/maintenance.md).
    travel_s: float | None = None

    def to_dict(self) -> dict:
        return {
            "old": self.old.value,
            "new": self.new.value,
            "source": self.source,
            "reason": self.reason,
            "at": self.at,
            "travel_s": None if self.travel_s is None else round(self.travel_s, 2),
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
        self._since_restored = False  # since came from the shadow, not our clock
        self._since_mono = clock.monotonic()
        self.fault: str | None = None
        self.last_dir: str | None = None  # "up" / "down": direction of the last known travel
        self.departed = True  # False until the reed we started from lets go
        self._full_run = False  # the current run started at an end (for travel_s)
        self._moving_since = self._since_mono
        self._edge_mono = self._since_mono  # when the reeds last began to change
        self._left_at: float | None = None  # when this run's reed let go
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

    def reeds(self, closed: bool, open_: bool, at: float | None = None) -> list[Transition]:
        """New debounced reed readings. at: when the first edge came in
        (monotonic); the debounce, and a relay pulse holding up the loop, make
        this call come up to 0.5 s later."""
        prev = (self.closed, self.open)
        if (closed, open_) == prev:
            return []
        self.closed, self.open = closed, open_
        self._edge_mono = self._clock.monotonic() if at is None else at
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
            return self._start(DoorState.OPENING, source, departed=False, full=True)
        if s == DoorState.OPEN:
            return self._start(DoorState.CLOSING, source, departed=False, full=True)
        if s in MOVING:
            if not self.departed:
                # Stopped (or reversed) before its reed let go: it's still at the
                # end it started from.
                back = DoorState.CLOSED if s == DoorState.OPENING else DoorState.OPEN
                return self._to(back, source, "stopped")
            if s == DoorState.CLOSING and self.timing.closing_press_reverses:
                # This opener sends a closing door back up instead of stopping it.
                return self._start(DoorState.OPENING, source, departed=True, reason="reversed")
            # A press while opening stops the door.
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
        if self.reason != "boot":
            return False
        if self._clock.synced() and not since <= self.since:
            # A since after our own boot makes no sense. (Before NTP has set
            # the clock, our boot time is wrong, so there's nothing to compare.)
            return False
        self.since = since
        self._since_restored = True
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
                # Too long to still be moving: someone stopped it with the wall
                # button, or it reached an end whose reed didn't see it.
                return self._to(DoorState.PARTIAL, self.source, "travel_timeout")
        elif s == DoorState.UNKNOWN and now - self._since_mono >= self.timing.travel_timeout_s:
            # Long enough that it can't still be moving.
            if self.closed and self.open:
                # A press during a both-reeds fault changed nothing.
                self.fault = "both_reeds"
                return self._to(DoorState.FAULT, LOCAL, "both_reeds")
            if not (self.closed or self.open):
                return self._to(DoorState.PARTIAL, LOCAL, "no_reed")  # it's part-way
        return []

    def clock_jumped(self, seconds: float) -> None:
        """The wall clock was stepped (NTP setting it after boot). Move our own
        timestamp with it; one restored from the shadow was right already."""
        if not self._since_restored:
            self.since += seconds
        self.boot = replace(self.boot, at=self.boot.at + seconds)

    # -- helpers ----------------------------------------------------------------

    def _start(
        self,
        moving: DoorState,
        source: str,
        *,
        departed: bool,
        reason: str = "pressed",
        full: bool = False,
    ) -> list[Transition]:
        self.departed = departed
        self._full_run = full
        self._left_at = None
        self.last_dir = "up" if moving == DoorState.OPENING else "down"
        self._moving_since = self._clock.monotonic()
        return self._to(moving, source, reason)

    def _depart(self, moving: DoorState, direction: str) -> list[Transition]:
        self._left_at = self._edge_mono
        if self.state == moving and not self.departed:
            # Our own press, now confirmed by the reed letting go.
            self.departed = True
            return []
        self.departed = True
        self._full_run = True  # a reed just let go: it left an end
        self.last_dir = direction
        self._moving_since = self._clock.monotonic()
        return self._to(moving, self._recent_press_source() or LOCAL, "departed")

    def _arrive(self, target: DoorState) -> list[Transition]:
        heading = DoorState.OPENING if target == DoorState.OPEN else DoorState.CLOSING
        self.last_dir = "up" if target == DoorState.OPEN else "down"
        self.departed = True
        if self.state == heading:
            travel = None
            if self._full_run and self._left_at is not None:
                travel = self._edge_mono - self._left_at
            return self._to(target, self.source, "arrived", travel)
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

    def _to(
        self, new: DoorState, source: str, reason: str, travel_s: float | None = None
    ) -> list[Transition]:
        old = self.state
        if new == old:
            return []
        self.state = new
        self.source = source
        self.reason = reason
        self.since = self._clock.wall()
        self._since_restored = False
        self._since_mono = self._clock.monotonic()
        if new != DoorState.FAULT:
            self.fault = None
        return [Transition(old, new, source, reason, self.since, travel_s)]
