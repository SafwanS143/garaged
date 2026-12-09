"""Settings, read from a TOML file (on the Pi: /etc/garaged/garaged.toml)."""

from __future__ import annotations

import dataclasses
import os
import socket
import tempfile
import tomllib
from dataclasses import dataclass
from pathlib import Path

from .hardware import MAX_PULSE_S
from .machine import Timing

DEFAULT_CONFIG = Path("/etc/garaged/garaged.toml")


def default_socket() -> str:
    """Unix socket on the Pi. Windows Python has no Unix sockets, so laptop
    runs there use TCP on loopback."""
    if hasattr(socket, "AF_UNIX"):
        return "/run/garaged/garaged.sock"
    return "tcp:127.0.0.1:7878"


def default_snapshot_dir() -> str:
    if os.name == "posix":
        return "/var/lib/garaged/snapshots"
    return str(Path(tempfile.gettempdir()) / "garaged-snapshots")


@dataclass(frozen=True)
class Config:
    hardware: str = "fake"  # "real" (relay/reeds/camera on GPIO) or "fake" (simulated door)
    socket: str = dataclasses.field(default_factory=default_socket)
    snapshot_dir: str = dataclasses.field(default_factory=default_snapshot_dir)
    snapshot_keep: int = 100  # newest snapshots kept on the Pi

    # GPIO (BCM numbers). The relay pin is also hard-coded in config.txt and in
    # the systemd unit's ExecStopPost; change all three together.
    relay_pin: int = 17
    closed_reed_pin: int = 22
    open_reed_pin: int = 23
    buzzer_pin: int = 27
    buzzer_active_high: bool = True

    pulse_s: float = 0.4
    debounce_s: float = 0.05
    travel_timeout_s: float = 18.5
    start_timeout_s: float = 4.0
    attribution_s: float = 6.0
    press_cooldown_s: float = 3.0
    resync_s: float = 60.0

    # Fake hardware only.
    sim_travel_s: float = 13.2
    sim_start: str = "closed"  # closed | open | middle

    def __post_init__(self) -> None:
        if self.hardware not in ("real", "fake"):
            raise ValueError(f"hardware must be 'real' or 'fake', not {self.hardware!r}")
        if not 0.1 <= self.pulse_s <= MAX_PULSE_S:
            raise ValueError(f"pulse_s must be between 0.1 and {MAX_PULSE_S} s")
        if not 0.005 <= self.debounce_s <= 0.5:
            raise ValueError("debounce_s must be between 0.005 and 0.5 s")
        if self.travel_timeout_s <= self.start_timeout_s:
            raise ValueError("travel_timeout_s must be longer than start_timeout_s")
        for name in ("start_timeout_s", "attribution_s", "resync_s", "sim_travel_s"):
            if getattr(self, name) <= 0:
                raise ValueError(f"{name} must be positive")

    @property
    def timing(self) -> Timing:
        return Timing(
            travel_timeout_s=self.travel_timeout_s,
            start_timeout_s=self.start_timeout_s,
            attribution_s=self.attribution_s,
        )


def load(path: Path | None, **overrides) -> Config:
    """Read `path` (if given) and apply `overrides` on top. Unknown keys are an
    error, so a typo can't silently fall back to a default."""
    values: dict = {}
    if path is not None:
        with open(path, "rb") as f:
            values.update(tomllib.load(f))
    values.update({k: v for k, v in overrides.items() if v is not None})

    fields = {f.name: f for f in dataclasses.fields(Config)}
    unknown = sorted(set(values) - set(fields))
    if unknown:
        raise ValueError(f"unknown setting(s) in {path}: {', '.join(unknown)}")
    for name, value in values.items():
        expected = fields[name].type
        if expected == "float" and isinstance(value, int) and not isinstance(value, bool):
            values[name] = float(value)
        elif not _type_ok(expected, values[name]):
            raise ValueError(f"{name} should be {expected}, got {value!r}")
    return Config(**values)


def _type_ok(expected: str, value: object) -> bool:
    if expected == "bool":
        return isinstance(value, bool)
    if expected == "int":
        return isinstance(value, int) and not isinstance(value, bool)
    if expected == "float":
        return isinstance(value, float)
    if expected == "str":
        return isinstance(value, str)
    return True
