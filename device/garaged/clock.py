"""Time sources: the real one, and a fake one that tests move by hand."""

from __future__ import annotations

import time
from pathlib import Path
from typing import Protocol

# systemd-timesyncd creates this file once the clock has been set over NTP.
# The Pi has no RTC battery: until then the clock reads the time it was last
# saved at shutdown, which can be hours behind.
TIMESYNC_FLAG = Path("/run/systemd/timesync/synchronized")
TIMESYNCD = (Path("/usr/lib/systemd/systemd-timesyncd"), Path("/lib/systemd/systemd-timesyncd"))


class Clock(Protocol):
    def monotonic(self) -> float:
        """Seconds on a clock that never jumps; use it for timers and durations."""
        ...

    def wall(self) -> float:
        """Unix time; use it only for timestamps people or the cloud will read."""
        ...

    def sleep(self, seconds: float) -> None: ...

    def synced(self) -> bool:
        """False while the wall clock is known not to be set yet (just booted,
        no NTP answer so far). True when set, or when we can't tell."""
        ...


class RealClock:
    def monotonic(self) -> float:
        return time.monotonic()

    def wall(self) -> float:
        return time.time()

    def sleep(self, seconds: float) -> None:
        time.sleep(seconds)

    def synced(self) -> bool:
        if not any(p.exists() for p in TIMESYNCD):
            return True  # not a timesyncd system (a laptop): trust the OS
        return TIMESYNC_FLAG.exists()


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
        self.is_synced = True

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

    def synced(self) -> bool:
        return self.is_synced

    def jump_wall(self, seconds: float) -> None:
        """Step the wall clock, like NTP setting it after boot. The monotonic
        clock doesn't move."""
        self._wall_offset += seconds

    def set(self, mono: float) -> None:
        """Move to `mono`; never backwards."""
        self._mono = max(self._mono, mono)
