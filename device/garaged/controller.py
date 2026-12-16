"""The controller: commands in, relay presses out, door state kept current.

Runs on the event loop thread. Owns the safety rules:
- the relay is only ever held for `pulse_s` (capped at MAX_PULSE_S), inside
  try/finally so it is released even if something goes wrong mid-pulse;
- it never presses while the door is moving, unless the intent is `stop`;
- `open` / `close` do nothing when the door is already there;
- a close with warn_s=5 beeps for 5 s first, and a stop (or open) cancels it.
"""

from __future__ import annotations

import logging
import threading
import time
from collections import deque
from collections.abc import Callable
from dataclasses import dataclass, replace
from pathlib import Path

from . import __version__
from .clock import Clock
from .config import Config
from .hardware import MAX_PULSE_S, Hardware
from .loop import EventLoop, Handle
from .machine import MOVING, DoorMachine, DoorState, Transition

log = logging.getLogger("garaged")

INTENTS = ("open", "close", "stop", "press")
WARN_CHOICES = (0, 5)
TICK_S = 0.25
BEEP_S = 0.5
# A step in the wall clock bigger than this (NTP setting it after boot; the
# Pi has no RTC battery) moves our timestamps with it. NTP's small slews
# stay well under it.
CLOCK_JUMP_S = 2.0


class RelayStuckError(RuntimeError):
    """The relay could not be switched off. The daemon exits so systemd's
    ExecStopPost drives the pin low."""


@dataclass(frozen=True)
class Result:
    ok: bool
    code: str  # pressed | scheduled | cancelled | noop | refused | invalid
    message: str
    state: str

    def to_dict(self) -> dict:
        return {"ok": self.ok, "code": self.code, "message": self.message, "state": self.state}


@dataclass
class _Warning:
    source: str
    ends_at: float  # monotonic
    beeper: Handle
    fire: Handle


class Controller:
    def __init__(self, cfg: Config, hw: Hardware, loop: EventLoop, clock: Clock) -> None:
        self.cfg = cfg
        self.hw = hw
        self.loop = loop
        self.clock = clock
        self.machine = DoorMachine(
            cfg.timing, clock, hw.closed_reed.is_active, hw.open_reed.is_active
        )
        self.listeners: list[Callable[[Transition], None]] = []
        # Called after the wall clock jumped and our timestamps were corrected.
        self.clock_listeners: list[Callable[[], None]] = []
        self._wall_offset = clock.wall() - clock.monotonic()
        # Extra sections for status(), e.g. "cloud" from the IoT link.
        self.status_extras: dict[str, Callable[[], dict]] = {}
        self.history: deque[Transition] = deque([self.machine.boot], maxlen=200)
        self._settle: Handle | None = None
        self._warning: _Warning | None = None
        self._last_press: float | None = None  # monotonic
        self._last_press_wall: float | None = None
        self._started_wall = clock.wall()
        self._camera_lock = threading.Lock()
        hw.closed_reed.on_change(self._edge_any_thread)
        hw.open_reed.on_change(self._edge_any_thread)

    def start(self) -> None:
        boot = self.machine.boot
        log.info(
            "door %s at boot (reeds closed=%s open=%s, %s hardware)",
            boot.new,
            self.machine.closed,
            self.machine.open,
            self.hw.kind,
        )
        self.loop.call_every(TICK_S, self._tick)
        self.loop.call_every(self.cfg.resync_s, self._resync)

    # -- reed edges, debounce, resync -------------------------------------------

    def _edge_any_thread(self) -> None:
        # GPIO callbacks arrive on the driver's thread; hand over to the loop.
        self.loop.post(self._edge)

    def _edge(self) -> None:
        # Wait until the inputs have been quiet for debounce_s, then read them.
        if self._settle is not None:
            self._settle.cancel()
        self._settle = self.loop.call_later(self.cfg.debounce_s, self._settled)

    def _settled(self) -> None:
        self._settle = None
        self._emit(self.machine.reeds(*self._read_reeds()))

    def _resync(self) -> None:
        """Insurance against a missed edge: re-read both reeds now and then."""
        if self._settle is not None:
            return  # an edge is being debounced right now
        reading = self._read_reeds()
        if reading != (self.machine.closed, self.machine.open):
            log.warning(
                "resync: reeds read closed=%s open=%s but last edge said closed=%s open=%s",
                *reading,
                self.machine.closed,
                self.machine.open,
            )
            self._emit(self.machine.reeds(*reading))

    def _read_reeds(self) -> tuple[bool, bool]:
        return bool(self.hw.closed_reed.is_active), bool(self.hw.open_reed.is_active)

    def _tick(self) -> None:
        self._check_clock()
        self._emit(self.machine.tick())

    def _check_clock(self) -> None:
        offset = self.clock.wall() - self.clock.monotonic()
        jump, self._wall_offset = offset - self._wall_offset, offset
        if abs(jump) < CLOCK_JUMP_S:
            return
        log.warning(
            "wall clock jumped %+.1f s (NTP setting it after boot?); correcting timestamps", jump
        )
        self.machine.clock_jumped(jump)
        self.history = deque(
            (replace(t, at=t.at + jump) for t in self.history), maxlen=self.history.maxlen
        )
        self._started_wall += jump
        if self._last_press_wall is not None:
            self._last_press_wall += jump
        for listener in self.clock_listeners:
            listener()

    def _emit(self, transitions: list[Transition]) -> None:
        for t in transitions:
            self.history.append(t)
            warn = t.new == DoorState.FAULT or t.reason == "travel_timeout"
            fault = f" fault={self.machine.fault}" if t.new == DoorState.FAULT else ""
            travel = f" in {t.travel_s:.1f} s" if t.travel_s is not None else ""
            log.log(
                logging.WARNING if warn else logging.INFO,
                "door %s -> %s (%s, %s)%s%s",
                t.old,
                t.new,
                t.reason,
                t.source,
                travel,
                fault,
            )
            if self._warning is not None and t.new != DoorState.OPEN:
                self._end_warning(f"door is now {t.new}")
            for listener in self.listeners:
                listener(t)

    # -- commands ----------------------------------------------------------------

    def command(self, intent: str, source: str = "cli", warn_s: int = 0) -> Result:
        result = self._command(intent, source, warn_s)
        log.info(
            "command %s (source=%s warn_s=%s): %s, %s",
            intent,
            source,
            warn_s,
            result.code,
            result.message,
        )
        return result

    def _command(self, intent: str, source: str, warn_s: int) -> Result:
        if intent not in INTENTS:
            return self._result("invalid", f"unknown intent {intent!r}; use {', '.join(INTENTS)}")
        if isinstance(warn_s, bool) or warn_s not in WARN_CHOICES:
            return self._result("invalid", "warn_s must be 0 or 5")
        if not isinstance(source, str) or not source or len(source) > 64:
            return self._result("invalid", "source must be a short name")

        state = self.machine.state

        if intent == "stop":
            if self._warning is not None:
                self._end_warning(f"stop from {source}")
                return self._result("cancelled", "close cancelled; the door stays open")
            if state in MOVING:
                self._press(source)
                if self.machine.state == DoorState.OPENING and state == DoorState.CLOSING:
                    return self._result("pressed", "reversing: the door goes back up")
                return self._result("pressed", "stopping the door")
            return self._result("noop", "the door isn't moving")

        if self._warning is not None:
            if intent == "open":
                self._end_warning(f"open from {source}")
                return self._result("cancelled", "close cancelled; the door stays open")
            if intent == "close":
                return self._result("noop", "already closing (warning beep in progress)")
            return self._result("refused", "a close warning is in progress; send stop to cancel")

        if intent == "open":
            if state in (DoorState.OPEN, DoorState.OPENING):
                return self._result("noop", f"already {state.lower()}")
            if state != DoorState.CLOSED:
                return self._refusal(state)
            return self._press_checked(source, "opening")

        if intent == "close":
            if state in (DoorState.CLOSED, DoorState.CLOSING):
                return self._result("noop", f"already {state.lower()}")
            if state != DoorState.OPEN:
                return self._refusal(state)
            if warn_s:
                if refusal := self._cooldown_refusal():
                    return refusal
                self._start_warning(source, warn_s)
                return self._result("scheduled", f"beeping for {warn_s} s, then closing")
            return self._press_checked(source, "closing")

        # intent == "press": the raw button, for a part-way door (the app puts it
        # behind a confirmation). Still never while moving or unknown.
        if state in MOVING or state == DoorState.UNKNOWN:
            return self._refusal(state)
        return self._press_checked(source, "pressed")

    def _refusal(self, state: DoorState) -> Result:
        if state in MOVING:
            msg = "the door is moving; send stop first"
        elif state == DoorState.PARTIAL:
            msg = "the door is part-way; check the camera, then use press"
        elif state == DoorState.FAULT:
            msg = f"door fault ({self.machine.fault}); check the camera, then use press"
        else:
            msg = "door position unknown (it may be moving); wait for it to reach an end"
        return self._result("refused", msg)

    def _cooldown_refusal(self) -> Result | None:
        if self._last_press is None:
            return None
        wait = self.cfg.press_cooldown_s - (self.clock.monotonic() - self._last_press)
        if wait > 0:
            return self._result("refused", f"pressed moments ago; try again in {wait:.1f} s")
        return None

    def _press_checked(self, source: str, message: str) -> Result:
        if refusal := self._cooldown_refusal():
            return refusal
        self._press(source)
        return self._result("pressed", message)

    def _result(self, code: str, message: str) -> Result:
        ok = code not in ("refused", "invalid")
        return Result(ok, code, message, self.machine.state.value)

    # -- the relay ---------------------------------------------------------------

    def _press(self, source: str) -> None:
        self._pulse()
        self._last_press = self.clock.monotonic()
        self._last_press_wall = self.clock.wall()
        self._emit(self.machine.pressed(source))

    def _pulse(self) -> None:
        seconds = min(self.cfg.pulse_s, MAX_PULSE_S)
        relay = self.hw.relay
        relay.on()
        try:
            self.clock.sleep(seconds)
        finally:
            try:
                relay.off()
            except Exception as exc:
                log.critical("relay did not switch off: %s", exc)
                raise RelayStuckError(str(exc)) from exc

    # -- pre-close warning -----------------------------------------------------------

    def _start_warning(self, source: str, warn_s: int) -> None:
        log.info("close warning: beeping for %s s", warn_s)
        self.hw.buzzer.on()
        buzzing = [True]

        def beep() -> None:
            buzzing[0] = not buzzing[0]
            (self.hw.buzzer.on if buzzing[0] else self.hw.buzzer.off)()

        beeper = self.loop.call_every(BEEP_S, beep)
        fire = self.loop.call_later(warn_s, self._warning_done)
        self._warning = _Warning(source, self.clock.monotonic() + warn_s, beeper, fire)

    def _warning_done(self) -> None:
        warning = self._warning
        if warning is None:
            return
        self._end_warning(None)
        if self.machine.state != DoorState.OPEN:
            log.info("close warning ended but the door is %s; not pressing", self.machine.state)
            return
        self._press(warning.source)

    def _end_warning(self, cancelled_by: str | None) -> None:
        warning = self._warning
        if warning is None:
            return
        self._warning = None
        warning.beeper.cancel()
        warning.fire.cancel()
        self.hw.buzzer.off()
        if cancelled_by:
            log.info("close warning cancelled: %s", cancelled_by)

    # -- status & snapshot -----------------------------------------------------------

    def status(self) -> dict:
        m = self.machine
        warning = None
        if self._warning is not None:
            remaining = max(0.0, self._warning.ends_at - self.clock.monotonic())
            warning = {"remaining_s": round(remaining, 1), "source": self._warning.source}
        return {
            "state": m.state.value,
            "state_since": m.since,
            "source": m.source,
            "reason": m.reason,
            "fault": m.fault,
            "reeds": {"closed": m.closed, "open": m.open},
            "warning": warning,
            "last_press": self._last_press_wall,
            "hardware": self.hw.kind,
            "version": __version__,
            "started": self._started_wall,
            **{name: fn() for name, fn in self.status_extras.items()},
        }

    def log(self) -> list[dict]:
        """Door events since the daemon started (the last 200), oldest first."""
        return [t.to_dict() for t in self.history]

    def snapshot(self) -> dict:
        """Take a photo. Thread-safe; doesn't go through the loop, so a slow
        camera never delays a stop command."""
        directory = Path(self.cfg.snapshot_dir)
        directory.mkdir(parents=True, exist_ok=True)
        with self._camera_lock:
            stamp = time.strftime("%Y%m%d-%H%M%S", time.localtime(self.clock.wall()))
            path = directory / f"{stamp}.jpg"
            n = 1
            while path.exists():
                n += 1
                path = directory / f"{stamp}-{n}.jpg"
            self.hw.camera.capture(path)
            self._prune(directory)
        return {"path": str(path), "bytes": path.stat().st_size}

    def _prune(self, directory: Path) -> None:
        shots = sorted(directory.glob("*.jpg"), key=lambda p: (p.stat().st_mtime_ns, p.name))
        for old in shots[: max(0, len(shots) - self.cfg.snapshot_keep)]:
            old.unlink(missing_ok=True)
