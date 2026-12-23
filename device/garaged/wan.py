"""The WAN log: each stretch with the cloud connection down (docs/v2.md, §5).

While the MQTT connection is down, the Pi pings its router every PING_S. On
reconnect, each outage goes up on `<prefix>/wan`:

    {"down_at": 1797700000.0, "up_at": 1797700420.5, "down_s": 420.5,
     "reason": "keepalive timeout", "pings": 14, "router_ok": 14,
     "wifi_drops": 0, "restarted": false}

router_ok == pings: the house network was fine, so the internet (or AWS)
was the problem, and a LAN path would have kept the door usable from a
phone at home. router_ok == 0: the Wi-Fi or the router was down too, and
nothing on the LAN would have helped. An IoT rule stores them in the
garaged-history table, so after a few weeks this answers "how often would
the fallback have helped".

Outages are kept in a small JSON file until they've been published, so a
restart (or the Wi-Fi watchdog's reboot) mid-outage doesn't lose one: it's
closed at the last time the Pi was seen alive and marked `restarted`.

Durations are counted on the monotonic clock, and the start worked back from
the time of the reconnect: after a power cut the wall clock is wrong until the
internet is back, and NTP setting it must not look like (or stretch) an outage.
"""

from __future__ import annotations

import json
import logging
import os
import socket
import struct
from collections.abc import Callable
from pathlib import Path

from .clock import Clock

log = logging.getLogger("garaged")

PING_S = 30.0
MAX_QUEUE = 500  # outages kept for publishing; the oldest go first
BOOT_GRACE_S = 30.0  # a first connect slower than this counts as an outage


def default_gateway(route_file: str = "/proc/net/route") -> str | None:
    """The default route's gateway, e.g. '192.168.12.1' (Linux only)."""
    try:
        with open(route_file) as f:
            next(f)
            for line in f:
                fields = line.split()
                if len(fields) > 2 and fields[1] == "00000000":
                    return socket.inet_ntoa(struct.pack("<L", int(fields[2], 16)))
    except (OSError, StopIteration, ValueError):
        pass
    return None


def ping(host: str, timeout: float = 1.0) -> bool:
    """One ICMP echo without root: an ICMP datagram socket (Linux allows it
    for the groups in net.ipv4.ping_group_range, all of them on Debian)."""
    try:
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM, socket.IPPROTO_ICMP) as s:
            s.settimeout(timeout)
            s.connect((host, 0))
            s.send(struct.pack("!BBHHH", 8, 0, 0, 0, 1) + b"garaged")
            data = s.recv(64)
            return len(data) >= 8 and data[0] == 0  # echo reply
    except OSError:
        return False


def router_ok() -> bool:
    gw = default_gateway()
    return gw is not None and ping(gw)


class WanLog:
    def __init__(
        self,
        clock: Clock,
        path: Path | None,
        check_router: Callable[[], bool] = router_ok,
        wifi_drops: Callable[[], int | None] = lambda: None,
    ) -> None:
        self.clock = clock
        self.path = path
        self.check_router = check_router
        self.wifi_drops = wifi_drops
        self.queue: list[dict] = []
        self.current: dict | None = None  # the outage under way
        self.ever_connected = False
        self._started = clock.monotonic()
        self._load()

    # -- events (loop thread) ---------------------------------------------------------

    def disconnected(self, reason: str) -> None:
        if self.current is not None or not self.ever_connected:
            return
        now = self.clock.wall()
        self.current = {
            "down_at": round(now, 3),
            "reason": reason[:80],
            "pings": 0,
            "router_ok": 0,
            "seen_at": round(now, 3),
            "_mono": self.clock.monotonic(),
            "_drops": self.wifi_drops(),
        }
        self._save()

    def connected(self) -> list[dict]:
        """The connection is back: close the outage under way (if any) and
        return everything waiting to be published."""
        now = self.clock.wall()
        if not self.ever_connected:
            self.ever_connected = True
            if self.clock.monotonic() - self._started > BOOT_GRACE_S:
                # Started without a connection (internet down at boot).
                self.current = {
                    "_mono": self._started,
                    "reason": "no connection since garaged started",
                    "pings": 0,
                    "router_ok": 0,
                    "_drops": None,
                }
        if self.current is not None:
            c, self.current = self.current, None
            drops_then, drops_now = c.pop("_drops", None), self.wifi_drops()
            c.pop("seen_at", None)
            down_s = self.clock.monotonic() - c.pop("_mono")
            c["down_at"] = round(now - down_s, 3)
            c["up_at"] = round(now, 3)
            c["down_s"] = round(down_s, 1)
            if drops_then is not None and drops_now is not None:
                c["wifi_drops"] = max(0, drops_now - drops_then)
            c["restarted"] = False
            self.queue.append(c)
            del self.queue[:-MAX_QUEUE]
            log.info(
                "wan: connection was down %.0f s (%s; router answered %d of %d pings)",
                c["down_s"],
                c["reason"],
                c["router_ok"],
                c["pings"],
            )
        self._save()
        return list(self.queue)

    def published(self, records: list[dict]) -> None:
        self.queue = [r for r in self.queue if r not in records]
        self._save()

    def record(self, ok: bool) -> None:
        """One router ping's answer (taken off the loop thread every PING_S
        while down: it blocks up to a second)."""
        if self.current is None:
            return
        self.current["pings"] += 1
        self.current["router_ok"] += int(ok)
        self.current["seen_at"] = round(self.clock.wall(), 3)
        self._save()

    @property
    def down(self) -> bool:
        return self.current is not None

    # -- the file -----------------------------------------------------------------

    def _load(self) -> None:
        if self.path is None or not self.path.exists():
            return
        try:
            data = json.loads(self.path.read_text())
            self.queue = [r for r in data.get("queue", []) if isinstance(r, dict)][-MAX_QUEUE:]
            open_one = data.get("current")
        except (OSError, ValueError, AttributeError) as exc:
            log.warning("wan: couldn't read %s (%s); starting afresh", self.path, exc)
            return
        if isinstance(open_one, dict) and "down_at" in open_one:
            # garaged stopped mid-outage: close it at the last sign of life.
            end = open_one.get("seen_at") or open_one["down_at"]
            open_one.pop("seen_at", None)
            open_one.pop("_drops", None)
            open_one.pop("_mono", None)  # another boot's, or another run's
            open_one.update(up_at=end, down_s=round(end - open_one["down_at"], 1), restarted=True)
            self.queue.append(open_one)
        self._save()

    def _save(self) -> None:
        if self.path is None:
            return
        tmp = self.path.with_suffix(".tmp")
        try:
            tmp.write_text(json.dumps({"queue": self.queue, "current": self.current}))
            os.replace(tmp, self.path)
        except OSError as exc:
            log.warning("wan: couldn't save %s: %s", self.path, exc)
