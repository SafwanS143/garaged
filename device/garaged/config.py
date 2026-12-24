"""Settings, read from a TOML file (on the Pi: /etc/garaged/garaged.toml)."""

from __future__ import annotations

import dataclasses
import os
import re
import socket
import tempfile
import tomllib
from dataclasses import dataclass
from pathlib import Path

from .hardware import MAX_PULSE_S
from .hours import Hours
from .machine import Timing

DEFAULT_CONFIG = Path("/etc/garaged/garaged.toml")


def default_socket() -> str:
    """Unix socket on the Pi. Windows Python has no Unix sockets, so laptop
    runs there use TCP on loopback."""
    if hasattr(socket, "AF_UNIX"):
        return "/run/garaged/garaged.sock"
    return "tcp:127.0.0.1:7878"


def default_frames_path() -> str:
    if os.path.isdir("/dev/shm"):
        return "/dev/shm/garaged-frames"
    return str(Path(tempfile.gettempdir()) / "garaged-frames")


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
    # v2: the camera runs all the time (frames for the motion check and the
    # collector; snapshots from a camera that's already exposed). false = the
    # v1 behaviour, opening it per snapshot or live session (no motion check).
    camera_always_on: bool = True
    camera_idle_fps: int = 5  # while nobody watches live video

    # The frame ring (frames.py): the newest lores grey frames in shared
    # memory, readable by the frames_group (garaged-vision, garagectl).
    frames_path: str = dataclasses.field(default_factory=default_frames_path)
    frames_slots: int = 24  # ~1.6 s at 15 fps, ~4.8 s at 5 fps
    frames_group: str = "garaged-frames"

    # Motion check before a press while PARTIAL or FAULT (motion.py). Regions
    # are x0, y0, x1, y1 as fractions of the frame; `garagectl roi` draws them.
    # door: the door panels only (no floor, no walls). ref: a still, detailed
    # part of the picture outside the door, whose sharpness drops when the
    # opener vibrates; [] = no blur signal. The defaults are placeholders: set
    # both on the Pi.
    motion_check: bool = True  # false: press as in v1, no camera check
    motion_door_roi: tuple[float, ...] = (0.2, 0.2, 0.8, 0.8)
    motion_ref_roi: tuple[float, ...] = ()
    motion_gap_s: float = 0.5  # the two frames compared are this far apart
    motion_blur_ratio: float = 0.78  # sharpness now / baseline below this = motor running
    motion_travel_min: float = 0.6  # fraction of door strips agreeing on a shift (5 of 8)
    motion_travel_lag_px: float = 1.0  # door-crop rows (120 high)

    # garaged-vision, the frame collector (vision.py): its own process and
    # user, reading the frame ring. Frames are training data for the
    # door-state model; they never leave the Pi except to the laptop.
    vision_dir: str = "/var/lib/garaged-vision"
    vision_cap_gb: float = 8.0  # oldest baseline frames go first past this
    vision_min_free: float = 0.2  # and whenever the card has less than this free
    vision_baseline_s: float = 300.0  # one frame every 5 min, whatever happens
    vision_night: str = "02:00-06:00"  # local time: a frame every vision_night_s
    vision_night_s: float = 60.0
    vision_motion_per_hour: int = 60  # frames saved when something moves at rest
    vision_jpeg_quality: int = 85

    # The night watch (watch.py, docs/vision.md): looks for a cat and hands
    # garaged a message with its photo. Off while vision_model is empty. Turn
    # it on only after the IoT policy allows the detections topic (Terraform):
    # IoT Core drops the connection otherwise.
    vision_model: str = ""  # on the Pi: /opt/garaged/models/yolo26s-coco-640.param
    # The visible floor, x0, y0, x1, y1 as fractions of the frame: looked at
    # a second time at full resolution. [] = only the whole frame.
    vision_floor_roi: tuple[float, ...] = ()
    vision_cat_min: float = 0.5  # score to count as a cat (docs/vision.md has the tests)
    vision_sweep_s: float = 60.0  # a look this often while nothing moves
    vision_cat_hours: str = "02:00-04:00"  # until the app's setting arrives
    vision_settings: str = "/var/lib/garaged/vision/settings.json"  # garaged writes it

    # GPIO (BCM numbers). The relay pin is also hard-coded in config.txt and in
    # the systemd unit's ExecStopPost; change all three together.
    relay_pin: int = 17
    closed_reed_pin: int = 22
    open_reed_pin: int = 23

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

    # Live video (WebRTC via Kinesis Video Streams). Off while
    # live_credentials_endpoint is empty. The helper gets AWS credentials from
    # the IoT credentials provider with the device certificate above.
    live_credentials_endpoint: str = ""  # xxxx.credentials.iot.<region>.amazonaws.com
    live_role_alias: str = "garage-door-1-live"
    live_channel: str = "garage-door-1"  # KVS signalling channel
    live_helper: str = "/opt/garaged/bin/garaged-live"
    # 960x720 is the snapshot mode (full field of view) scaled down. The frame
    # rate drops towards live_min_fps in the dark so each frame can expose
    # longer. The Pi 5 has no hardware encoder: libx264 in software.
    live_width: int = 960
    live_height: int = 720
    live_fps: int = 15
    live_min_fps: int = 10
    live_bitrate_kbps: int = 1200
    live_idle_s: float = 60.0  # stop this long after the app last asked to keep watching
    live_max_s: float = 600.0  # and this long after the last tap, whatever the app asks
    live_linger_s: float = 20.0  # and this long after the last viewer left

    # Home access (lan.py, docs/lan.md): the second socket for garaged-lan,
    # the allow-list from the cloud and the queue of LAN commands. Off while
    # lan_socket is empty. Turn it on only after the IoT policy allows the
    # config and audit topics: IoT Core drops the connection otherwise.
    lan_socket: str = ""  # on the Pi: /run/garaged/lan.sock
    lan_group: str = "garaged-lan"
    lan_dir: str = "/var/lib/garaged/lan"
    lan_identity: str = "/var/lib/garaged-lan/identity.json"  # garaged-lan's fingerprint and port
    lan_acl_max_age_s: float = 7 * 86400.0  # decision D7: trusted 7 days without the cloud
    lan_audit_max: int = 10_000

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
        if not 1 <= self.camera_idle_fps <= 30:
            raise ValueError("camera_idle_fps must be between 1 and 30")
        if not 4 <= self.frames_slots <= 256:
            raise ValueError("frames_slots must be between 4 and 256")
        _check_roi("motion_door_roi", self.motion_door_roi)
        if self.motion_ref_roi:
            _check_roi("motion_ref_roi", self.motion_ref_roi)
        if not 0.2 <= self.motion_gap_s <= 2.0:
            raise ValueError("motion_gap_s must be between 0.2 and 2 s")
        if not 0 < self.motion_blur_ratio < 1:
            raise ValueError("motion_blur_ratio must be between 0 and 1")
        if self.motion_travel_lag_px <= 0:
            raise ValueError("motion_travel_lag_px must be positive")
        if not 0 < self.motion_travel_min <= 1:
            raise ValueError("motion_travel_min must be a fraction (0-1]")
        if not 0.5 <= self.vision_cap_gb <= 100:
            raise ValueError("vision_cap_gb must be between 0.5 and 100")
        if not 0.05 <= self.vision_min_free <= 0.9:
            raise ValueError("vision_min_free must be a fraction between 0.05 and 0.9")
        if not re.fullmatch(r"\d\d:\d\d-\d\d:\d\d", self.vision_night):
            raise ValueError('vision_night must look like "02:00-06:00"')
        if self.vision_baseline_s < 10 or self.vision_night_s < 5:
            raise ValueError("vision_baseline_s must be >= 10 s and vision_night_s >= 5 s")
        if not 0 <= self.vision_motion_per_hour <= 600:
            raise ValueError("vision_motion_per_hour must be between 0 and 600")
        if not 50 <= self.vision_jpeg_quality <= 95:
            raise ValueError("vision_jpeg_quality must be between 50 and 95")
        if self.vision_floor_roi:
            _check_roi("vision_floor_roi", self.vision_floor_roi)
        if not 0.2 <= self.vision_cat_min <= 0.95:
            raise ValueError("vision_cat_min must be between 0.2 and 0.95")
        if not 10 <= self.vision_sweep_s <= 3600:
            raise ValueError("vision_sweep_s must be between 10 and 3600 s")
        Hours.parse(self.vision_cat_hours)
        if not (160 <= self.live_width <= 1296 and 120 <= self.live_height <= 972):
            raise ValueError("live video size must be within 160x120 and 1296x972")
        if self.live_width % 16 or self.live_height % 8:
            raise ValueError("live_width must be a multiple of 16 and live_height of 8")
        if not 1 <= self.live_min_fps <= self.live_fps <= 30:
            raise ValueError("need 1 <= live_min_fps <= live_fps <= 30")
        if not 200 <= self.live_bitrate_kbps <= 4000:
            raise ValueError("live_bitrate_kbps must be between 200 and 4000")
        if not 15 <= self.live_idle_s <= self.live_max_s <= 3600:
            raise ValueError("need 15 <= live_idle_s <= live_max_s <= 3600")
        if self.live_linger_s < 5:
            raise ValueError("live_linger_s must be at least 5 s")
        if self.lan_socket and not self.lan_socket.startswith("/"):
            raise ValueError("lan_socket must be an absolute path (a Unix socket)")
        if not 3600 <= self.lan_acl_max_age_s <= 90 * 86400:
            raise ValueError("lan_acl_max_age_s must be between 1 hour and 90 days")
        if not 100 <= self.lan_audit_max <= 100_000:
            raise ValueError("lan_audit_max must be between 100 and 100000")
        if self.live_credentials_endpoint and not self.region:
            raise ValueError("live video needs iot_endpoint (the region comes from it)")

    @property
    def region(self) -> str:
        """AWS region, from iot_endpoint (xxxx-ats.iot.<region>.amazonaws.com)."""
        m = re.search(r"\.iot\.([a-z0-9-]+)\.amazonaws\.com$", self.iot_endpoint)
        return m.group(1) if m else ""

    @property
    def live_enabled(self) -> bool:
        return bool(self.live_credentials_endpoint and self.iot_endpoint)

    @property
    def lan_enabled(self) -> bool:
        return bool(self.lan_socket)

    @property
    def timing(self) -> Timing:
        return Timing(
            travel_timeout_s=self.travel_timeout_s,
            start_timeout_s=self.start_timeout_s,
            attribution_s=self.attribution_s,
            closing_press_reverses=self.closing_press == "reverse",
        )


def _check_roi(name: str, roi: tuple[float, ...]) -> None:
    if len(roi) != 4 or not all(isinstance(v, int | float) for v in roi):
        raise ValueError(f"{name} must be [x0, y0, x1, y1] (fractions of the frame)")
    x0, y0, x1, y1 = roi
    if not (0 <= x0 < x1 <= 1 and 0 <= y0 < y1 <= 1):
        raise ValueError(f"{name} must have 0 <= x0 < x1 <= 1 and 0 <= y0 < y1 <= 1")
    if (x1 - x0) < 0.1 or (y1 - y0) < 0.05:
        raise ValueError(f"{name} is too small to judge motion in")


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
        elif expected.startswith("tuple") and isinstance(value, list | tuple):
            values[name] = tuple(float(v) if isinstance(v, int | float) else v for v in value)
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
    if expected.startswith("tuple"):
        return isinstance(value, tuple)
    return True
