from __future__ import annotations

import os

import pytest
from hypothesis import settings

from garaged import fake
from garaged.clock import FakeClock
from garaged.config import Config
from garaged.controller import Controller
from garaged.loop import EventLoop
from garaged.machine import DoorState

# The randomized tests (test_hostile_input.py, test_door_safety.py). "quick" tries
# the same cases every time, so CI never fails on a change that didn't cause it.
# "long" tries new ones: HYPOTHESIS_PROFILE=long, before a change that matters.
settings.register_profile("quick", max_examples=100, deadline=None, derandomize=True)
settings.register_profile("long", max_examples=3000, deadline=None)
settings.load_profile(os.environ.get("HYPOTHESIS_PROFILE", "quick"))


class Rig:
    """A daemon on fake hardware with a fake clock: everything a test needs."""

    def __init__(self, tmp_path, start: str = "closed", **cfg) -> None:
        self.clock = FakeClock()
        self.loop = EventLoop(self.clock)
        self.cfg = Config(hardware="fake", snapshot_dir=str(tmp_path / "snaps"), **cfg)
        self.hw = fake.build(
            self.loop,
            self.clock,
            travel_s=self.cfg.sim_travel_s,
            start=start,
            closing_press=self.cfg.closing_press,
        )
        self.door = self.hw.sim
        self.relay = self.hw.relay
        self.ctl = Controller(self.cfg, self.hw, self.loop, self.clock)
        self.transitions = []
        self.ctl.listeners.append(self.transitions.append)
        self.ctl.start()

    @property
    def state(self) -> DoorState:
        return self.ctl.machine.state

    def advance(self, seconds: float) -> None:
        self.loop.advance(seconds)

    def cmd(self, intent: str, source: str = "app"):
        return self.ctl.command(intent, source)

    def path(self) -> list[str]:
        """States passed through so far, e.g. ['OPENING', 'OPEN']."""
        return [t.new.value for t in self.transitions]


@pytest.fixture
def rig(tmp_path):
    return Rig(tmp_path)


@pytest.fixture
def make_rig(tmp_path):
    def make(start: str = "closed", **cfg) -> Rig:
        return Rig(tmp_path, start, **cfg)

    return make
