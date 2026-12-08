"""The real GPIO wiring, checked against gpiozero's mock pins: right pins,
relay active-high and off at start, reeds active when pulled to ground."""

from __future__ import annotations

import pytest

gpiozero = pytest.importorskip("gpiozero")
from gpiozero.pins.mock import MockFactory  # noqa: E402

from garaged import real  # noqa: E402
from garaged.config import Config  # noqa: E402


@pytest.fixture
def pins():
    factory = MockFactory()
    old = gpiozero.Device.pin_factory
    gpiozero.Device.pin_factory = factory
    yield factory
    factory.reset()
    gpiozero.Device.pin_factory = old


@pytest.fixture
def hw(pins):
    hardware = real.build(Config(hardware="real"))
    yield hardware
    hardware.close()


def test_relay_starts_off_and_is_active_high(hw, pins):
    relay_pin = pins.pin(17)
    assert relay_pin.state is False
    hw.relay.on()
    assert relay_pin.state is True and hw.relay.is_on
    hw.relay.off()
    assert relay_pin.state is False and not hw.relay.is_on


def test_reeds_use_pull_ups_and_are_active_low(hw, pins):
    closed_pin = pins.pin(22)
    assert closed_pin.pull == "up"
    assert pins.pin(23).pull == "up"
    calls = []
    hw.closed_reed.on_change(lambda: calls.append(hw.closed_reed.is_active))
    closed_pin.drive_low()  # magnet next to the switch: contact closes to GND
    assert hw.closed_reed.is_active
    closed_pin.drive_high()
    assert not hw.closed_reed.is_active
    assert calls == [True, False]


def test_buzzer_starts_off(hw, pins):
    assert pins.pin(27).state is False
    hw.buzzer.on()
    assert pins.pin(27).state is True


def test_close_releases_the_pins(pins):
    hardware = real.build(Config(hardware="real"))
    hardware.relay.on()
    hardware.close()
    assert pins.pin(17).state is False
