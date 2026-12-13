"""Real hardware: relay, reeds and buzzer on GPIO (gpiozero + lgpio), camera via picamera2.

gpiozero and picamera2 come from apt on the Pi (python3-gpiozero, python3-lgpio,
python3-picamera2); they are imported here only, so the rest of the daemon and
the tests run anywhere.
"""

from __future__ import annotations

import logging
import os
import threading
import time
from collections.abc import Callable
from contextlib import ExitStack
from pathlib import Path

from .config import Config
from .hardware import Hardware

log = logging.getLogger("garaged.hw")

# Where libcamera's Raspberry Pi tuning files live, per ISP ("pisp" on a Pi 5,
# "vc4" before it). The same places picamera2's load_tuning_file searches.
TUNING_DIRS = ("/usr/local/share/libcamera/ipa/rpi", "/usr/share/libcamera/ipa/rpi")


class GpioRelay:
    def __init__(self, pin: int) -> None:
        from gpiozero import DigitalOutputDevice

        # DFR0473 is active-high: pin high = contacts closed = button pressed.
        # initial_value=False keeps it low, as config.txt already set it at boot.
        self._dev = DigitalOutputDevice(pin, active_high=True, initial_value=False)

    def on(self) -> None:
        self._dev.on()

    def off(self) -> None:
        self._dev.off()

    @property
    def is_on(self) -> bool:
        return bool(self._dev.value)

    def close(self) -> None:
        self._dev.off()
        self._dev.close()


class GpioReed:
    def __init__(self, pin: int) -> None:
        from gpiozero import DigitalInputDevice

        # Switch between the pin and GND with the internal pull-up: magnet near
        # = contact closed = pin low = active. No bounce_time: the daemon
        # debounces both reeds together.
        self._dev = DigitalInputDevice(pin, pull_up=True, bounce_time=None)

    @property
    def is_active(self) -> bool:
        return bool(self._dev.is_active)

    def on_change(self, callback: Callable[[], None]) -> None:
        self._dev.when_activated = lambda: callback()
        self._dev.when_deactivated = lambda: callback()

    def close(self) -> None:
        self._dev.close()


class GpioBuzzer:
    def __init__(self, pin: int, active_high: bool) -> None:
        from gpiozero import DigitalOutputDevice

        self._dev = DigitalOutputDevice(pin, active_high=active_high, initial_value=False)

    def on(self) -> None:
        self._dev.on()

    def off(self) -> None:
        self._dev.off()

    def close(self) -> None:
        self._dev.off()
        self._dev.close()


class PiCamera:
    """Opens the camera per snapshot, so a missing or broken camera never stops
    the daemon from starting; snapshots just fail with an error."""

    def __init__(self, size: tuple[int, int], tuning: str = "", rotation: int = 0) -> None:
        self.size = size
        self.tuning = tuning
        self.rotation = rotation
        # picamera2 (and numpy under it) takes a second or two to import on
        # the Pi; do it now in the background so the first snapshot is quicker.
        threading.Thread(target=_import_picamera2, name="picamera2-import", daemon=True).start()

    def capture(self, path: Path) -> None:
        from libcamera import Transform
        from picamera2 import Picamera2

        # Point libcamera at the tuning file *before* anything starts it. The
        # check just below starts libcamera, and libcamera reads this variable
        # once, when it starts. Give a real path, not picamera2's tuning dict:
        # for a dict, picamera2 writes a temp file, sets the variable to it,
        # deletes the file once the camera is open and leaves the variable set,
        # so the next snapshot's check found a deleted file and saw no camera.
        tuning = None
        if self.tuning:
            platform = "vc4" if Picamera2.platform.name == "VC4" else "pisp"
            tuning = find_tuning_file(self.tuning, platform)
            os.environ["LIBCAMERA_RPI_TUNING_FILE"] = tuning
        else:
            os.environ.pop("LIBCAMERA_RPI_TUNING_FILE", None)
        if not Picamera2.global_camera_info():
            raise RuntimeError("no camera found; check the ribbon cable is seated at both ends")
        cam = Picamera2(tuning=tuning)
        try:
            # 180 degrees is a flip both ways, done by the sensor itself.
            flip = int(self.rotation == 180)
            transform = Transform(hflip=flip, vflip=flip)
            config = cam.create_still_configuration(main={"size": self.size}, transform=transform)
            cam.configure(config)
            cam.start()
            # Let auto-exposure settle before the frame is taken. (Not
            # start_and_capture_file: it switches to picamera2's own default
            # still mode, full sensor size, ignoring the configure above.)
            time.sleep(1)
            cam.capture_file(str(path))
            cam.stop()
        finally:
            cam.close()


def find_tuning_file(name: str, platform: str, dirs: tuple[str, ...] = TUNING_DIRS) -> str:
    """Full path of a libcamera tuning file such as ov5647_noir.json."""
    for base in dirs:
        path = os.path.join(base, platform, name)
        if os.path.isfile(path):
            return path
    raise RuntimeError(f"camera tuning file {name} not found in {', '.join(dirs)} ({platform})")


def _import_picamera2() -> None:
    try:
        import picamera2  # noqa: F401
    except Exception as exc:
        log.warning("picamera2 not available, snapshots will fail: %s", exc)


def build(cfg: Config) -> Hardware:
    with ExitStack() as stack:
        relay = GpioRelay(cfg.relay_pin)
        stack.callback(relay.close)
        closed_reed = GpioReed(cfg.closed_reed_pin)
        stack.callback(closed_reed.close)
        open_reed = GpioReed(cfg.open_reed_pin)
        stack.callback(open_reed.close)
        buzzer = GpioBuzzer(cfg.buzzer_pin, cfg.buzzer_active_high)
        stack.callback(buzzer.close)
        closers = stack.pop_all()  # everything opened: hand ownership to Hardware
    return Hardware(
        kind="real",
        relay=relay,
        closed_reed=closed_reed,
        open_reed=open_reed,
        buzzer=buzzer,
        camera=PiCamera(
            (cfg.snapshot_width, cfg.snapshot_height), cfg.camera_tuning, cfg.camera_rotation
        ),
        _closers=[closers.close],
    )
