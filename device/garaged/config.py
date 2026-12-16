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
    # 1296x972 is an OV5647 binned mode: full field of view, better in low
    # light, and a ~200-400 KB JPEG that uploads in well under a second.
    snapshot_width: int = 1296
    snapshot_height: int = 972
    # libcamera tuning file, e.g. "ov5647_noir.json" for a camera without an
    # IR-cut filter (night-vision modules), or "" for the sensor's default.
    camera_tuning: str = ""
    camera_rotation: int = 0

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
    # What the opener does on a press while closing: "reverse" (back up; this
    # opener, checked Dec 15) or "stop". Also used by the simulated door.
    closing_press: str = "reverse"
    press_cooldown_s: float = 3.0
    resync_s: float = 60.0

    # Fake hardware only.
    sim_travel_s: float = 13.2
    sim_start: str = "closed"  # closed | open | middle

    # AWS IoT Core link. Off while iot_endpoint is empty; local control works
    # the same with or without it.
    iot_endpoint: str = ""
    thing_name: str = "garage-door-1"  # also the MQTT client ID
    topic_prefix: str = "garage/door-1"
    iot_cert_file: str = "/etc/garaged/certs/device.crt"
    iot_key_file: str = "/etc/garaged/certs/device.key"
    iot_ca_file: str = "/etc/garaged/certs/AmazonRootCA1.pem"
    command_max_ttl_s: float = 10.0  # a command's own ttl can only be shorter
    clock_skew_s: float = 2.0  # how far in the future issued_at may be
    heartbeat_s: float = 300.0  # re-report the shadow this often, even if nothing changed

    def __post_init__(self) -> None:
        if self.hardware not in ("real", "fake"):
            raise ValueError(f"hardware must be 'real' or 'fake', not {self.hardware!r}")
        if not 0.1 <= self.pulse_s <= MAX_PULSE_S:
            raise ValueError(f"pulse_s must be between 0.1 and {MAX_PULSE_S} s")
        if not 0.005 <= self.debounce_s <= 0.5:
            raise ValueError("debounce_s must be between 0.005 and 0.5 s")
        if self.closing_press not in ("reverse", "stop"):
            raise ValueError(
                f"closing_press must be 'reverse' or 'stop', not {self.closing_press!r}"
            )
        if self.travel_timeout_s <= self.start_timeout_s:
            raise ValueError("travel_timeout_s must be longer than start_timeout_s")
        for name in ("start_timeout_s", "attribution_s", "resync_s", "sim_travel_s"):
            if getattr(self, name) <= 0:
                raise ValueError(f"{name} must be positive")
        if not 1 <= self.command_max_ttl_s <= 30:
            raise ValueError("command_max_ttl_s must be between 1 and 30 s")
        if not 0 <= self.clock_skew_s <= 10:
            raise ValueError("clock_skew_s must be between 0 and 10 s")
        if self.heartbeat_s < 30:
            raise ValueError("heartbeat_s must be at least 30 s")
        if not (64 <= self.snapshot_width <= 2592 and 64 <= self.snapshot_height <= 1944):
            raise ValueError("snapshot size must be within 64x64 and 2592x1944")
        if "/" in self.camera_tuning or "\\" in self.camera_tuning:
            raise ValueError("camera_tuning is a file name like ov5647_noir.json, not a path")
        if self.camera_rotation not in (0, 180):
            # The sensor can flip but not turn 90 degrees.
            raise ValueError("camera_rotation must be 0 or 180")

    @property
    def timing(self) -> Timing:
        return Timing(
            travel_timeout_s=self.travel_timeout_s,
            start_timeout_s=self.start_timeout_s,
            attribution_s=self.attribution_s,
            closing_press_reverses=self.closing_press == "reverse",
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
