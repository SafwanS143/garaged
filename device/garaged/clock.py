"""Time sources: the real one, and a fake one that tests move by hand."""

from __future__ import annotations

import time
from typing import Protocol


class Clock(Protocol):
    def monotonic(self) -> float:
        """Seconds on a clock that never jumps; use it for timers and durations."""
        ...

    def wall(self) -> float:
        """Unix time; use it only for timestamps people or the cloud will read."""
        ...

    def sleep(self, seconds: float) -> None: ...


class RealClock:
    def monotonic(self) -> float:
        return time.monotonic()

    def wall(self) -> float:
        return time.time()

    def sleep(self, seconds: float) -> None:
        time.sleep(seconds)


class FakeClock:
    """A clock that only moves when told to.

    `sleep` moves time forward at once (so a 400 ms relay pulse takes no real
    time in tests) and records how long each sleep was.
    """

    def __init__(self, wall_start: float = 1_800_000_000.0) -> None:
        self._mono = 1000.0
        self._wall_offset = wall_start - self._mono
        self.sleeps: list[float] = []
        # Tests can set this to make the next sleep() raise, e.g. to check that
        # the relay is released when a pulse is interrupted.
        self.fail_next_sleep: BaseException | None = None

    def monotonic(self) -> float:
        return self._mono

    def wall(self) -> float:
        return self._wall_offset + self._mono

    def sleep(self, seconds: float) -> None:
        self.sleeps.append(seconds)
        if self.fail_next_sleep is not None:
            exc, self.fail_next_sleep = self.fail_next_sleep, None
            raise exc
        self._mono += seconds

    def set(self, mono: float) -> None:
        """Move to `mono`; never backwards."""
        self._mono = max(self._mono, mono)
