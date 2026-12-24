"""When the night watch looks, and when it says there's a cat (watch.py, hours.py)."""

from __future__ import annotations

import time

import numpy as np
import pytest

from garaged.detect import Detection
from garaged.frames import Frame, FrameState
from garaged.hours import Hours
from garaged.watch import Watch

FPS = 5
CAT = Detection("cat", 0.8, (0.4, 0.5, 0.6, 0.8))
FAINT = Detection("cat", 0.35, CAT.box)
DOG = Detection("dog", 0.9, CAT.box)


def clock(hour: int, minute: int = 0):
    return time.struct_time((2026, 12, 24, hour, minute, 0, 3, 358, 0))


class Night:
    """Frames at 5 fps from 02:00, and a model that says what the test tells it."""

    def __init__(self, sweep_s: float = 60, hours: tuple[str, ...] = ("02:00-04:00",)) -> None:
        self.t = 0.0
        self.offset_min = 0
        self.watch = Watch(0.5, sweep_s, self.local)
        self.watch.hours = tuple(Hours.parse(h) for h in hours)
        self.scene = np.full((720, 960), 50, np.uint8)
        self.door = FrameState("CLOSED", closed=True)
        self.sees: list[Detection] = []
        self.looks: list[tuple[float, str]] = []
        self.cats = []

    def local(self, _wall: float) -> time.struct_time:
        m = 120 + self.offset_min + int(self.t // 60)
        return clock(m // 60 % 24, m % 60)

    def run(self, seconds: float, moving: bool = False) -> list[tuple[float, str]]:
        first = len(self.looks)
        for i in range(round(seconds * FPS)):
            self.t += 1 / FPS
            grey = self.scene.copy()
            if moving:  # something cat-sized crossing the floor
                x = 300 + (i * 12) % 300
                grey[500:570, x : x + 150] = 80
            f = Frame(i + 1, self.t, 1.8e9 + self.t, 200_000, 8.0, 3.0, self.door, grey)
            if self.watch.due(f):
                self.looks.append((self.t, self.watch.why))
                if (s := self.watch.result(f, self.sees)) is not None:
                    self.cats.append(s)
        return self.looks[first:]


def test_nothing_moving_is_one_look_a_minute():
    night = Night()
    looks = night.run(5 * 60)
    assert [why for _, why in looks] == ["sweep"] * 5


def test_movement_is_looked_at_within_a_second_or_so_then_twice_a_second():
    night = Night()
    night.run(30)
    start = night.t
    looks = night.run(4, moving=True)
    assert looks[0][0] - start <= 1.2 and {why for _, why in looks} == {"motion"}
    assert len(looks) >= 5
    night.run(10)
    assert [why for _, why in night.run(60)] == ["sweep"]  # settled again


def test_sensor_noise_and_exposure_changes_are_not_movement():
    night = Night()
    rng = np.random.default_rng(1)
    night.scene = np.clip(50 + rng.normal(0, 6, (720, 960)), 0, 255).astype(np.uint8)
    night.run(5)
    night.scene = np.clip(65 + rng.normal(0, 6, (720, 960)), 0, 255).astype(np.uint8)
    night.run(50)
    assert {why for _, why in night.looks} == {"sweep"}


def test_a_cat_is_reported_once_per_visit():
    night = Night()
    night.sees = [CAT]
    night.run(10, moving=True)
    assert len(night.cats) == 1 and night.cats[0].cat == CAT
    night.run(600)  # it lies down and stays
    assert len(night.cats) == 1
    night.sees = []
    night.run(180)  # gone for more than two minutes
    night.sees = [CAT]
    night.run(10, moving=True)
    assert len(night.cats) == 2 and night.watch.summary()["cats"] == 2


def test_a_cat_lying_still_is_found_by_the_minute_look():
    night = Night()
    night.run(20)
    night.sees = [CAT]
    night.run(65)
    assert len(night.cats) == 1  # seen by the sweep, confirmed by the looks right after


@pytest.mark.parametrize("sees", [[FAINT], [DOG], []])
def test_anything_less_than_a_clear_cat_says_nothing(sees):
    night = Night()
    night.sees = sees
    night.run(60, moving=True)
    assert night.cats == []


def test_one_look_out_of_three_is_not_enough():
    night = Night()
    night.run(5)
    night.sees = [CAT]
    while not night.run(0.2, moving=True):
        pass
    night.sees = []
    night.run(30, moving=True)
    assert night.cats == []


def test_a_half_hidden_cat_keeps_the_visit_going():
    night = Night()
    night.sees = [CAT]
    night.run(5, moving=True)
    night.sees = [FAINT]
    night.run(300)
    night.sees = [CAT]
    night.run(10, moving=True)
    assert len(night.cats) == 1


def test_only_inside_the_hours():
    night = Night()
    night.offset_min = 118  # 03:58
    night.sees = [CAT]
    night.run(240, moving=True)
    assert night.looks and night.looks[-1][0] <= 120
    assert not night.watch.active
    assert Night(hours=()).run(120, moving=True) == []


def test_everyones_hours_count():
    night = Night(hours=("02:00-02:02", "02:01-02:03", "02:05-02:06"))
    looks = [t for t, _ in night.run(8 * 60, moving=True)]
    minutes = {int(t // 60) for t in looks}
    assert minutes == {0, 1, 2, 5}


def test_a_cat_still_there_when_someone_elses_hours_begin_is_reported_again():
    night = Night(hours=("02:00-04:00", "02:10-03:00"))
    night.sees = [CAT]
    night.run(9 * 60)
    assert len(night.cats) == 1
    night.run(3 * 60)  # 02:10 passes: the cloud tells the second person
    assert len(night.cats) == 2
    night.run(60 * 60)  # past 03:00: hours ending are not news
    assert len(night.cats) == 2


def test_switching_it_on_while_a_cat_is_there_tells_you():
    night = Night()
    night.sees = [CAT]
    night.run(60)
    night.watch.hours += (Hours.parse("01:00-05:00"),)
    night.run(65)
    assert len(night.cats) == 2


def test_a_moving_door_is_left_alone():
    night = Night()
    night.run(5)
    night.door = FrameState("OPENING")
    assert night.run(13, moving=True) == []


def test_live_video_slows_the_looks_down():
    night = Night()
    night.door = FrameState("CLOSED", closed=True, live=True)
    night.sees = [CAT]
    assert len(night.run(30, moving=True)) <= 4
    assert len(night.cats) == 1  # still told, a few seconds later


@pytest.mark.parametrize(
    ("hours", "inside", "outside"),
    [
        ("02:00-04:00", [(2, 0), (3, 59)], [(1, 59), (4, 0)]),
        ("22:30-06:00", [(23, 0), (5, 59)], [(6, 0), (22, 29)]),
    ],
)
def test_hours(hours, inside, outside):
    h = Hours.parse(hours)
    assert all(h.contain(clock(*t)) for t in inside) and not any(
        h.contain(clock(*t)) for t in outside
    )


@pytest.mark.parametrize(
    "bad", ["", "2-4", "02:00", "24:00-01:00", "02:60-03:00", "02:00-02:00", None, "a:b-c:d"]
)
def test_bad_hours(bad):
    with pytest.raises(ValueError):
        Hours.parse(bad)
