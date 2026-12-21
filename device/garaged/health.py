"""The Pi's own health, sent with every shadow report (docs/iot.md).

Read from /sys and /proc, so it needs no extra packages or privileges. Any
reading that isn't available (not a Pi, no Wi-Fi) is left out rather than
guessed. The cloud graphs these and alarms on them (docs/observability.md).
"""

from __future__ import annotations

import logging
from collections import deque
from pathlib import Path

from .clock import Clock

log = logging.getLogger("garaged")

DAY_S = 24 * 3600


class Health:
    def __init__(self, clock: Clock, wifi: str = "wlan0", root: str = "/") -> None:
        self.clock = clock
        self.wifi = wifi
        self.root = Path(root)
        self._carrier: int | None = None  # last carrier_changes reading
        self._drops: deque[float] = deque()  # monotonic times Wi-Fi was seen to drop
        self._drops_total = 0

    def drops_total(self) -> int | None:
        """Wi-Fi drops since the daemon started (None: can't tell)."""
        self._count_drops()
        return self._drops_total if self._carrier is not None else None

    def sample(self) -> dict:
        out: dict = {}
        if (t := self._cpu_c()) is not None:
            out["cpu_c"] = t
        if (dbm := self._wifi_dbm()) is not None:
            out["wifi_dbm"] = dbm
        self._count_drops()
        if self._carrier is not None:
            out["wifi_drops_24h"] = len(self._drops)
            out["wifi_drops"] = self._drops_total
        if (up := self._uptime_s()) is not None:
            out["uptime_s"] = up
        return out

    # -- readings ------------------------------------------------------------------

    def _read(self, rel: str) -> str | None:
        try:
            return (self.root / rel).read_text()
        except OSError:
            return None

    def _cpu_c(self) -> float | None:
        raw = self._read("sys/class/thermal/thermal_zone0/temp")
        try:
            return round(int(raw) / 1000, 1) if raw else None
        except ValueError:
            return None

    def _wifi_dbm(self) -> int | None:
        # /proc/net/wireless: " wlan0: 0000   70.  -41.  -256  ..." (link, level, noise)
        raw = self._read("proc/net/wireless")
        for line in (raw or "").splitlines():
            name, _, rest = line.partition(":")
            if name.strip() != self.wifi:
                continue
            fields = rest.split()
            try:
                level = int(float(fields[2]))
            except (IndexError, ValueError):
                return None
            return level if -120 < level < 0 else None
        return None

    def _uptime_s(self) -> int | None:
        raw = self._read("proc/uptime")
        try:
            return int(float(raw.split()[0])) if raw else None
        except (IndexError, ValueError):
            return None

    def _count_drops(self) -> None:
        """Wi-Fi drops seen since the daemon started, and in the last 24 h.

        The kernel counts carrier changes (down and up) on the interface; a
        drop and reconnect adds 2. The daemon starts after Wi-Fi is up, so
        the first reading is the baseline."""
        raw = self._read(f"sys/class/net/{self.wifi}/carrier_changes")
        try:
            changes = int(raw) if raw else None
        except ValueError:
            changes = None
        now = self.clock.monotonic()
        if changes is not None:
            if self._carrier is not None and changes > self._carrier:
                drops = (changes - self._carrier + 1) // 2
                self._drops_total += drops
                self._drops.extend([now] * drops)
                log.info("health: Wi-Fi dropped %d time(s) since the last report", drops)
            self._carrier = changes
        while self._drops and now - self._drops[0] > DAY_S:
            self._drops.popleft()
