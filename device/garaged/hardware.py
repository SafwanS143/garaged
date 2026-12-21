"""What the daemon needs from the hardware, independent of real or fake parts."""

from __future__ import annotations

from collections.abc import Callable
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Protocol

if TYPE_CHECKING:
    from .fake import SimulatedDoor
    from .frames import FrameRing, FrameState

# The longest the relay may ever be held closed, whatever the config says.
# The opener registers even a very brief touch; a long press is never needed.
MAX_PULSE_S = 0.5


class Relay(Protocol):
    """Dry contact across opener terminals 1 and 2. on() = button held down."""

    def on(self) -> None: ...
    def off(self) -> None: ...
    @property
    def is_on(self) -> bool: ...


class Reed(Protocol):
    """A reed switch. Active = its magnet is next to it."""

    @property
    def is_active(self) -> bool: ...

    def on_change(self, callback: Callable[[], None]) -> None:
        """Call `callback` (from any thread) whenever the raw input changes.
        It may fire several times per real change; the daemon debounces."""
        ...


@dataclass(frozen=True)
class StreamSettings:
    """Live video: H.264 at this size, frame rate range and bitrate."""

    width: int
    height: int
    fps: int
    min_fps: int
    bitrate: int  # bits per second

    @property
    def keyframe_every(self) -> int:
        # A keyframe every 2 s. New viewers don't wait for it: they ask for
        # one (force_key_frame) as soon as they connect.
        return self.fps * 2


# Called from the encoder's thread with each encoded frame: H.264 Annex B
# bytes, whether it is a keyframe, and the capture time in microseconds.
FrameSink = Callable[[bytes, bool, int], None]


class Camera(Protocol):
    def start_frames(self, ring: FrameRing, door: Callable[[], FrameState]) -> None:
        """Always-on cameras: start the pipeline in the background and write
        every frame's grey plane into `ring`, tagged with door(). Returns at
        once. A no-op for cameras opened on demand."""
        ...

    def stats(self) -> dict:
        """Health: mode, running, fps, frames, restarts (see the shadow)."""
        ...

    def close(self) -> None:
        """Stop everything and release the camera."""
        ...

    def capture(self, path: Path) -> None:
        """Save a JPEG to `path`. While streaming, the photo is taken from
        the running stream (at the snapshot size) without stopping it."""
        ...

    def start_stream(self, sink: FrameSink, settings: StreamSettings) -> None:
        """Start the camera in video mode and send encoded frames to `sink`
        until stop_stream. Blocks until it has started."""
        ...

    def stop_stream(self) -> None:
        """Stop the stream and release the camera. Safe if not streaming."""
        ...

    def force_key_frame(self) -> None:
        """Make the next frame a keyframe (a viewer just joined or lost
        packets). Safe from any thread, and if not streaming."""
        ...


@dataclass
class Hardware:
    kind: str  # "real" or "fake"
    relay: Relay
    closed_reed: Reed
    open_reed: Reed
    camera: Camera
    sim: SimulatedDoor | None = None  # the pretend door, fake hardware only
    _closers: list[Callable[[], None]] = field(default_factory=list)

    def close(self) -> None:
        for closer in reversed(self._closers):
            closer()
        self._closers.clear()
