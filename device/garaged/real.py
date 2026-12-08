"""Real hardware: relay, reeds and buzzer on GPIO (gpiozero + lgpio), camera via picamera2.

gpiozero and picamera2 come from apt on the Pi (python3-gpiozero, python3-lgpio,
python3-picamera2); they are imported here only, so the rest of the daemon and
the tests run anywhere.
"""

from __future__ import annotations

import logging
from collections.abc import Callable
from contextlib import ExitStack
from pathlib import Path

from .config import Config
from .hardware import Hardware

log = logging.getLogger("garaged.hw")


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

    def capture(self, path: Path) -> None:
        from picamera2 import Picamera2

        cam = Picamera2()
        try:
            cam.configure(cam.create_still_configuration())
            # delay lets auto-exposure settle before the frame is taken.
            cam.start_and_capture_file(str(path), delay=1, show_preview=False)
        finally:
            cam.close()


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
        camera=PiCamera(),
        _closers=[closers.close],
    )
