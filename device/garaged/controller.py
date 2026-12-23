"""The controller: commands in, relay presses out, door state kept current.

Runs on the event loop thread. Owns the safety rules:
- the relay is only ever held for `pulse_s` (capped at MAX_PULSE_S), inside
  try/finally so it is released even if something goes wrong mid-pulse;
- it never presses while the door is moving, unless the intent is `stop`;
- `open` / `close` do nothing when the door is already there;
- after the door reverses on its own while closing (photo eye, an
  obstruction), remote `close` / `press` are refused until someone operates
  the door locally (wall button, remote, or `garagectl` on the Pi).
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
from .frames import FrameState
from .hardware import MAX_PULSE_S, Hardware
from .loop import EventLoop, FatalError, Handle
from .machine import LOCAL, MOVING, DoorMachine, DoorState, Transition

log = logging.getLogger("garaged")

INTENTS = ("open", "close", "stop", "press")
TICK_S = 0.25
# A step in the wall clock bigger than this (NTP setting it after boot; the
# Pi has no RTC battery) moves our timestamps with it. NTP's small slews
# stay well under it.
CLOCK_JUMP_S = 2.0


class RelayStuckError(FatalError):
    """The relay could not be switched off. The daemon exits so systemd's
    ExecStopPost drives the pin low."""


@dataclass(frozen=True)
class Result:
    ok: bool
    code: str  # pressed | noop | refused | paused | moving | no_camera | invalid
    message: str
    state: str
    motion: dict | None = None  # the motion check, when one ran (motion.Result.to_dict)

    def to_dict(self) -> dict:
        d = {"ok": self.ok, "code": self.code, "message": self.message, "state": self.state}
        if self.motion is not None:
            d["motion"] = self.motion
        return d


# States where the Pi can't tell from the reeds whether the door is moving,
# so a press is checked against the camera first (docs/v2.md, section 1).
BLIND = frozenset({DoorState.PARTIAL, DoorState.FAULT})


class NoCamera:
    """The motion checker when there's no frame ring."""

    def check(self):
        from .motion import Result as MotionResult

        return MotionResult("unavailable", reason="camera off")


def app_source(source: str) -> bool:
    """A command from the PWA ("app (Mom)"), where the person can see the door on
    the live camera. Voice keys ("voice (...)"), Google ("google (...)") and
    anything else can't, so they're the ones the reversal pause holds back."""
    return source.startswith("app (") and source.endswith(")")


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
        # Called with the wall time the reed let go, when it confirms that our
        # own press moved the door (for the per-hop latency metrics).
        self.motion_listeners: list[Callable[[float], None]] = []
        # Voice close is paused after the door reversed by itself while closing
        # (see app_source: the app is exempt, it has the camera).
        self.close_paused = False
        self._press_clears_pause = False
        self.pulse_at: float | None = None  # wall time the last pulse started
        # The first edge being debounced: wall time, and the monotonic clock.
        self._edge_at: float | None = None
        self._edge_mono: float | None = None
        self._wall_offset = clock.wall() - clock.monotonic()
        # Extra sections for status(), e.g. "cloud" from the IoT link.
        self.status_extras: dict[str, Callable[[], dict]] = {}
        self.history: deque[Transition] = deque([self.machine.boot], maxlen=200)
        self._settle: Handle | None = None
        self._last_press: float | None = None  # monotonic
        self._last_press_wall: float | None = None
        self._started_wall = clock.wall()
        self._camera_lock = threading.Lock()
        # The motion check (motion.Checker); daemon.py swaps in the real one.
        self.motion = NoCamera()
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
        at, mono = self.clock.wall(), self.clock.monotonic()
        self.loop.post(lambda: self._edge(at, mono))

    def _edge(self, at: float, mono: float) -> None:
        # Wait until the inputs have been quiet for debounce_s, then read them.
        if self._settle is not None:
            self._settle.cancel()
        else:
            self._edge_at, self._edge_mono = at, mono
        self._settle = self.loop.call_later(self.cfg.debounce_s, self._settled)

    def _settled(self) -> None:
        self._settle = None
        m = self.machine
        waiting = m.state in MOVING and not m.departed  # our press, reed not yet let go
        self._emit(m.reeds(*self._read_reeds(), at=self._edge_mono))
        if waiting and m.departed and m.state in MOVING and self._edge_at is not None:
            for listener in self.motion_listeners:
                listener(self._edge_at)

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
            self._pause_rule(t)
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
            for listener in self.listeners:
                listener(t)

    # -- the reversal pause -----------------------------------------------------

    def _pause_rule(self, t: Transition) -> None:
        if t.old == DoorState.CLOSING and t.reason == "reversal":
            # Back at the top without us asking: the photo eye or the opener's
            # force sensing saw something. Don't let Siri or Google close it
            # again until someone has looked: at the garage, or at the app's camera.
            if not self.close_paused:
                log.warning("door reversed while closing: voice close paused")
            self.close_paused = True
        elif t.source == LOCAL and self.close_paused:
            log.info("door operated locally: remote close allowed again")
            self.close_paused = False

    def restore(self, state: str, since: float, source: str, reason: str) -> bool:
        """After a restart: keep the shadow's state (DoorMachine.restore), and
        the reversal pause with it if the door hasn't moved since."""
        if not self.machine.restore(state, since, source, reason):
            return False
        if state == DoorState.OPEN and reason == "reversal":
            self.close_paused = True
            log.warning("door still open after a reversal: voice close stays paused")
        return True

    # -- commands ----------------------------------------------------------------

    def command(
        self, intent: str, source: str = "cli", remote: bool = False, confirm_motion: bool = False
    ) -> Result:
        """remote: it came from a phone or voice assistant (the cloud link),
        not from someone at the Pi. confirm_motion: the app's "Press anyway"
        after a `moving` answer (ignored from anything but the app)."""
        # Someone at the Pi or looking at the app's camera: their press clears
        # the reversal pause (in _press, before the shadow report goes out).
        self._press_clears_pause = not remote or app_source(source)
        result = self._command(intent, source, remote, confirm_motion)
        motion = ""
        if result.motion is not None:
            m = result.motion
            took = f" in {m['ms']:.0f} ms" if "ms" in m else ""
            motion = f" [motion check {m['result']}{took}: {_scores(m)}]"
        log.info(
            "command %s (source=%s): %s, %s%s", intent, source, result.code, result.message, motion
        )
        return result

    def _command(self, intent: str, source: str, remote: bool, confirm_motion: bool) -> Result:
        if intent not in INTENTS:
            return self._result("invalid", f"unknown intent {intent!r}; use {', '.join(INTENTS)}")
        if not isinstance(source, str) or not source or len(source) > 64:
            return self._result("invalid", "source must be a short name")

        state = self.machine.state
        if (
            remote
            and self.close_paused
            and not app_source(source)
            and intent in ("close", "press")
            and state not in MOVING
        ):
            return self._result(
                "paused",
                "the door reversed on its way down, so closing by voice is paused; "
                "check the camera in the app, then close it there or with the wall button",
            )

        if intent == "stop":
            if state in MOVING:
                self._press(source)
                if self.machine.state == DoorState.OPENING and state == DoorState.CLOSING:
                    return self._result("pressed", "reversing: the door goes back up")
                return self._result("pressed", "stopping the door")
            return self._result("noop", "the door isn't moving")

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
            return self._press_checked(source, "closing")

        # intent == "press": the raw button, for a part-way door (the app puts it
        # behind a confirmation). Still never while moving or unknown.
        if state in MOVING or state == DoorState.UNKNOWN:
            return self._refusal(state)
        if state not in BLIND or not self.cfg.motion_check:
            return self._press_checked(source, "pressed")
        if refusal := self._cooldown_refusal():
            return refusal
        return self._blind_press(source, remote, confirm_motion and app_source(source))

    def _blind_press(self, source: str, remote: bool, confirmed: bool) -> Result:
        """A press while PARTIAL or FAULT: someone may have just started the
        door with the wall button, and the reeds can't tell. Ask the camera.

        | who                 | moving               | camera unavailable  |
        | app                 | ack `moving` (asks)  | presses, says so    |
        | app, confirmed      | not checked: presses                       |
        | voice, Google       | ack `moving`         | ack `no_camera` (D1)|
        | garagectl on the Pi | presses (on site)    | presses             |
        """
        if confirmed:
            self._press(source)
            return self._result("pressed", "pressed (you confirmed)", {"result": "skipped"})
        r = self.motion.check()
        motion = r.to_dict()
        if remote and r.result == "moving":
            return self._result(
                "moving", "the door looks like it's moving, so the button wasn't pressed", motion
            )
        if remote and r.result == "unavailable" and not app_source(source):
            msg = f"can't see the door ({r.reason}), so the button wasn't pressed"
            return self._result("no_camera", msg, motion)
        self._press(source)
        if r.result == "unavailable":
            msg = f"pressed (couldn't check the camera: {r.reason})"
        elif r.result == "moving":
            msg = "pressed, though the door looked like it was moving"
        else:
            msg = "pressed"
        return self._result("pressed", msg, motion)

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

    def _result(self, code: str, message: str, motion: dict | None = None) -> Result:
        ok = code not in ("refused", "paused", "moving", "no_camera", "invalid")
        return Result(ok, code, message, self.machine.state.value, motion)

    # -- the relay ---------------------------------------------------------------

    def _press(self, source: str) -> None:
        self._pulse()
        self._last_press = self.clock.monotonic()
        self._last_press_wall = self.clock.wall()
        if self.close_paused and self._press_clears_pause:
            log.info("pressed from %s: voice close allowed again", source)
            self.close_paused = False
        self._emit(self.machine.pressed(source))

    def _pulse(self) -> None:
        seconds = min(self.cfg.pulse_s, MAX_PULSE_S)
        relay = self.hw.relay
        self.pulse_at = self.clock.wall()
        try:
            relay.on()  # inside: if it fails half-way, the contact may be closed
            self.clock.sleep(seconds)
        finally:
            try:
                relay.off()
            except Exception as exc:
                log.critical("relay did not switch off: %s", exc)
                raise RelayStuckError(str(exc)) from exc

    # -- the camera's view ------------------------------------------------------------

    def frame_state(self) -> FrameState:
        """What the door is doing, for tagging frames. Called from the camera's
        thread: it only reads a few attributes."""
        m = self.machine
        return FrameState(m.state.value, m.closed, m.open, m.since)

    # -- status & snapshot -----------------------------------------------------------

    def status(self) -> dict:
        m = self.machine
        return {
            "state": m.state.value,
            "state_since": m.since,
            "source": m.source,
            "reason": m.reason,
            "fault": m.fault,
            "reeds": {"closed": m.closed, "open": m.open},
            "last_press": self._last_press_wall,
            "close_paused": self.close_paused,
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


def _scores(m: dict) -> str:
    parts = []
    for key in ("blur", "travel", "lag_px"):
        if m.get(key) is not None:
            parts.append(f"{key} {m[key]:g}")
    if m.get("reason"):
        parts.append(m["reason"])
    return ", ".join(parts) or "-"
