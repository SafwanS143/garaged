"""Fake hardware, for tests and for running the daemon without the real parts.

`SimulatedDoor` stands in for the opener and the door: a press on the fake
relay starts, stops or reverses it, and it moves the fake reed switches as the
real door would (about 13 s end to end).
"""

from __future__ import annotations

import base64
import logging
from collections.abc import Callable
from pathlib import Path

from .clock import Clock
from .hardware import Hardware
from .loop import EventLoop

log = logging.getLogger("garaged")

# 32x24 grey JPEG, so a fake snapshot is still a real image file.
PLACEHOLDER_JPEG = base64.b64decode(
    "/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDABALDA4MChAODQ4SERATGCgaGBYWGDEjJR0oOjM9PDkzODdASFxOQERXRTc4"
    "UG1RV19iZ2hnPk1xeXBkeFxlZ2P/wAALCAAYACABAREA/8QAHwAAAQUBAQEBAQEAAAAAAAAAAAECAwQFBgcICQoL/8QA"
    "tRAAAgEDAwIEAwUFBAQAAAF9AQIDAAQRBRIhMUEGE1FhByJxFDKBkaEII0KxwRVS0fAkM2JyggkKFhcYGRolJicoKSo0"
    "NTY3ODk6Q0RFRkdISUpTVFVWV1hZWmNkZWZnaGlqc3R1dnd4eXqDhIWGh4iJipKTlJWWl5iZmqKjpKWmp6ipqrKztLW2"
    "t7i5usLDxMXGx8jJytLT1NXW19jZ2uHi4+Tl5ufo6erx8vP09fb3+Pn6/9oACAEBAAA/AKcUEk2fLXdjryKk+w3H/PP/"
    "AMeFH2G4/wCef/jwqOWCSHHmLtz05FXNK/5a/h/WtCis/Vf+WX4/0qnFPJDny22568CpPt1x/wA9P/HRR9uuP+en/joq"
    "OWeSbHmNux04Ff/Z"
)


class FakeRelay:
    def __init__(self, clock: Clock) -> None:
        self._clock = clock
        self.is_on = False
        self._on_at = 0.0
        self.pulses: list[tuple[float, float]] = []  # (monotonic start, seconds held)
        self.on_release: list[Callable[[], None]] = []  # called after each completed pulse

    def on(self) -> None:
        if not self.is_on:
            self.is_on = True
            self._on_at = self._clock.monotonic()

    def off(self) -> None:
        if not self.is_on:
            return
        self.is_on = False
        held = self._clock.monotonic() - self._on_at
        self.pulses.append((self._on_at, held))
        log.info("fake relay: would press the door button (held %.2f s)", held)
        for listener in self.on_release:
            listener()


class FakeReed:
    def __init__(self, active: bool = False) -> None:
        self._active = active
        self._callbacks: list[Callable[[], None]] = []

    @property
    def is_active(self) -> bool:
        return self._active

    def on_change(self, callback: Callable[[], None]) -> None:
        self._callbacks.append(callback)

    def set(self, active: bool, *, notify: bool = True) -> None:
        """Change the input. notify=False changes it without an edge callback,
        like an edge the GPIO driver missed."""
        if active == self._active:
            return
        self._active = active
        if notify:
            for callback in self._callbacks:
                callback()


class FakeCamera:
    """Snapshots are a placeholder JPEG. Streaming sends no frames (there's no
    encoder on a laptop); feed_frame() pushes one, for tests.

    With a frame ring (start_frames) and a simulated door it also draws grey
    frames of a pretend garage at fps: ceiling stripes on top, a door whose
    panel edges slide up as it opens, and the blur of a vibrating housing
    while the motor runs. Enough for the motion check to work end to end
    with --fake."""

    def __init__(self, loop: EventLoop | None = None, fps: int = 5) -> None:
        self.loop = loop
        self.door: SimulatedDoor | None = None
        self.fps = fps
        self.frames = 0
        self._ring = None
        self._state = None
        self._rng = None
        self.captures = 0
        self.stream_sink = None
        self.stream_settings = None
        self.streams_started = 0
        self.key_frames_forced = 0

    def capture(self, path: Path) -> None:
        path.write_bytes(PLACEHOLDER_JPEG)
        self.captures += 1

    def start_frames(self, ring, door_state) -> None:
        if self.loop is None or self.door is None:
            return
        import numpy as np

        self._ring, self._state = ring, door_state
        self._rng = np.random.default_rng(0)
        self.loop.call_every(1 / self.fps, self.render)

    def render(self) -> None:
        """Draw and store one frame of the pretend garage (loop thread)."""
        import numpy as np

        ring, door = self._ring, self.door
        if ring is None or door is None or self._rng is None:
            return
        h, w = ring.height, ring.width
        y = np.arange(h, dtype=np.float32)[:, None]
        x = np.arange(w, dtype=np.float32)[None, :]
        img = np.full((h, w), 90, np.float32) + 25 * np.sin(x / 23.0) * (y < 0.15 * h)
        top, bottom = 0.2 * h, 0.95 * h  # the door opening
        lift = door.position * (bottom - top)  # the door slides up out of view
        panel = (bottom - top) / 4
        in_door = (y >= top) & (y < bottom - lift)  # below it: the open gap
        edge = ((y - top + lift) % panel) < 0.06 * panel
        img = np.where(in_door, 140 + 60 * edge + 4 * np.sin(x / 41.0), img)
        img += self._rng.normal(0, 2.0, (h, w))
        if door.moving:  # the opener housing vibrates: every frame blurs
            img = (img + np.roll(img, 1, 0) + np.roll(img, 2, 0) + np.roll(img, 1, 1)) / 4
        clock = self.loop.clock
        ring.write(
            np.clip(img, 0, 255).astype(np.uint8),
            self._state(),
            clock.monotonic(),
            clock.wall(),
            exposure_us=20000,
            gain=1.0,
            lux=200.0,
        )
        self.frames += 1

    def stats(self) -> dict:
        return {
            "mode": "fake",
            "running": self._ring is not None,
            "fps": self.fps,
            "frames": self.frames,
            "restarts": 0,
        }

    def close(self) -> None:
        self._ring = None

    def start_stream(self, sink, settings) -> None:
        if self.stream_sink is not None:
            raise RuntimeError("already streaming")
        self.stream_sink = sink
        self.stream_settings = settings
        self.streams_started += 1

    def stop_stream(self) -> None:
        self.stream_sink = None

    def force_key_frame(self) -> None:
        if self.stream_sink is not None:
            self.key_frames_forced += 1

    @property
    def streaming(self) -> bool:
        return self.stream_sink is not None

    def feed_frame(self, data: bytes, key: bool, ts_us: int) -> None:
        if self.stream_sink is not None:
            self.stream_sink(data, key, ts_us)


UP, DOWN, STOPPED = 1, -1, 0


class SimulatedDoor:
    """A pretend door. Position 0.0 = closed, 1.0 = open.

    Behaves like the real opener: a press while opening stops the door; a press
    while closing sends it back up (or stops it, with closing_press_reverses
    off); a press while stopped part-way sends it the other way from its last
    travel. The
    CLOSED reed is active in the bottom `REED_ZONE` of travel and the OPEN reed
    in the top `REED_ZONE`, so a reed lets go a moment after the door starts.
    """

    REED_ZONE = 0.05  # about 0.66 s of travel at 13.2 s

    def __init__(
        self,
        loop: EventLoop,
        closed_reed: FakeReed,
        open_reed: FakeReed,
        travel_s: float = 13.2,
        position: float = 0.0,
        closing_press_reverses: bool = True,
    ) -> None:
        self._loop = loop
        self.closing_press_reverses = closing_press_reverses
        self._closed = closed_reed
        self._open = open_reed
        self.travel_s = travel_s
        self._p0 = position
        self._t0 = loop.clock.monotonic()
        self.direction = STOPPED
        self.last_direction = DOWN if position <= 0.5 else UP
        self._timer = None
        self.presses = 0
        self._apply_reeds(position)

    @property
    def position(self) -> float:
        elapsed = self._loop.clock.monotonic() - self._t0
        return min(1.0, max(0.0, self._p0 + self.direction * elapsed / self.travel_s))

    @property
    def moving(self) -> bool:
        return self.direction != STOPPED

    def press(self) -> None:
        """What the opener does when its button is pressed (by anyone)."""
        self.presses += 1
        if self.moving:
            reverse = self.direction == DOWN and self.closing_press_reverses
            self._halt()
            if reverse:
                self._start(UP)
            return
        p = self.position
        if p <= 0.0:
            self._start(UP)
        elif p >= 1.0:
            self._start(DOWN)
        else:
            self._start(-self.last_direction)

    def reverse(self) -> None:
        """Photo-eye or obstruction while closing: the opener sends it back up."""
        if self.direction == DOWN:
            self._halt()
            self._start(UP)

    def set_position(self, position: float) -> None:
        """Put the door somewhere, stopped (like moving it by hand)."""
        self._halt()
        self._p0 = min(1.0, max(0.0, position))
        self._apply_reeds(self._p0)

    def _start(self, direction: int) -> None:
        self._p0 = self.position
        self._t0 = self._loop.clock.monotonic()
        self.direction = direction
        self.last_direction = direction
        self._schedule_next()

    def _halt(self) -> None:
        self._p0 = self.position
        self._t0 = self._loop.clock.monotonic()
        self.direction = STOPPED
        if self._timer is not None:
            self._timer.cancel()
            self._timer = None

    def _schedule_next(self) -> None:
        z = self.REED_ZONE
        p = self._p0
        if self.direction == UP:
            stops = [b for b in (z, 1 - z, 1.0) if b > p]
        else:
            stops = [b for b in (1 - z, z, 0.0) if b < p]
        if not stops:  # already at the end it is heading for
            self.direction = STOPPED
            return
        target = stops[0]
        delay = abs(target - p) * self.travel_s
        self._timer = self._loop.call_later(delay, lambda: self._reach(target))

    def _reach(self, boundary: float) -> None:
        # Pin the position to the boundary exactly, so float rounding can't
        # leave the door a hair short of it.
        self._timer = None
        self._p0 = boundary
        self._t0 = self._loop.clock.monotonic()
        self._apply_reeds(boundary + self.direction * 1e-9)
        if boundary in (0.0, 1.0):
            self.direction = STOPPED
        else:
            self._schedule_next()

    def _apply_reeds(self, p: float) -> None:
        self._closed.set(p <= self.REED_ZONE)
        self._open.set(p >= 1 - self.REED_ZONE)


def build(
    loop: EventLoop,
    clock: Clock,
    *,
    travel_s: float = 13.2,
    start: str = "closed",
    closing_press: str = "reverse",
):
    """Fake hardware with a simulated door wired to the fake relay."""
    positions = {"closed": 0.0, "open": 1.0, "middle": 0.5}
    if start not in positions:
        raise ValueError(f"sim start must be one of {sorted(positions)}, not {start!r}")
    relay = FakeRelay(clock)
    closed_reed, open_reed = FakeReed(), FakeReed()
    door = SimulatedDoor(
        loop, closed_reed, open_reed, travel_s, positions[start], closing_press == "reverse"
    )
    relay.on_release.append(door.press)
    camera = FakeCamera(loop)
    camera.door = door
    return Hardware(
        kind="fake",
        relay=relay,
        closed_reed=closed_reed,
        open_reed=open_reed,
        camera=camera,
        sim=door,
    )
