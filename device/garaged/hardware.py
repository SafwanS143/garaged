"""What the daemon needs from the hardware, independent of real or fake parts."""

from __future__ import annotations

from collections.abc import Callable
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Protocol

if TYPE_CHECKING:
    from .fake import SimulatedDoor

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


class Buzzer(Protocol):
    def on(self) -> None: ...
    def off(self) -> None: ...


class Camera(Protocol):
    def capture(self, path: Path) -> None:
        """Save a JPEG to `path`."""
        ...


@dataclass
class Hardware:
    kind: str  # "real" or "fake"
    relay: Relay
    closed_reed: Reed
    open_reed: Reed
    buzzer: Buzzer
    camera: Camera
    sim: SimulatedDoor | None = None  # the pretend door, fake hardware only
    _closers: list[Callable[[], None]] = field(default_factory=list)

    def close(self) -> None:
        for closer in reversed(self._closers):
            closer()
        self._closers.clear()
