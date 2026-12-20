"""The frame collector's policy, labels and disk cap (vision.py)."""

from __future__ import annotations

import json
import time

import numpy as np
import pytest

from garaged.config import Config
from garaged.frames import Frame, FrameState
from garaged.vision import Policy, Save, Store

T0 = 1_797_800_000.0  # a Sunday afternoon, local time on the test machine doesn't matter
FPS = 5


def noon(_t: float) -> time.struct_time:
    return time.struct_time((2026, 12, 20, 12, 0, 0, 6, 354, 0))


def three_am(_t: float) -> time.struct_time:
    return time.struct_time((2026, 12, 20, 3, 0, 0, 6, 354, 0))


class Scene:
    """Frames at 5 fps with a door state that the test changes."""

    def __init__(self) -> None:
        self.t = T0
        self.seq = 0
        self.state = FrameState("CLOSED", closed=True, open=False, state_since=T0 - 3600)
        self.grey = np.full((72, 96), 120, np.uint8)

    def frame(self) -> Frame:
        self.seq += 1
        self.t += 1 / FPS
        return Frame(self.seq, self.t, self.t, 20000, 1.0, 200.0, self.state, self.grey.copy())

    def run(self, policy: Policy, seconds: float) -> list[Save]:
        out = []
        for _ in range(int(seconds * FPS)):
            out += policy.feed(self.frame())
        return out


def reasons(saves: list[Save]) -> list[str]:
    return [s.reason + (f":{s.phase}" if s.phase else "") for s in saves]


@pytest.fixture
def cfg() -> Config:
    return Config(vision_baseline_s=300, vision_night_s=60, vision_motion_per_hour=3)


def test_baseline_every_five_minutes(cfg):
    policy, scene = Policy(cfg, noon), Scene()
    saves = scene.run(policy, 11 * 60)
    assert reasons(saves) == ["baseline"] * 3  # 0, 5 and 10 min


def test_night_window_adds_one_a_minute(cfg):
    policy, scene = Policy(cfg, three_am), Scene()
    saves = scene.run(policy, 5 * 60)
    assert reasons(saves).count("night") == 4  # minute 0's frame is the baseline
    assert reasons(saves).count("baseline") == 1


def test_a_move_is_framed_before_during_and_after(cfg):
    policy, scene = Policy(cfg, noon), Scene()
    scene.run(policy, 10)  # the first baseline, then quiet
    scene.state = FrameState("OPENING", closed=False, open=False, state_since=scene.t)
    saves = scene.run(policy, 3.1)
    assert reasons(saves)[:2] == ["move:before", "move:travel"]
    assert reasons(saves).count("move:travel") == 3  # 1/s: at 0, 1 and 2 s
    before = saves[0].frame
    assert before.door.state == "CLOSED" and saves[1].frame.wall - before.wall == pytest.approx(
        1.0, abs=0.21
    )
    scene.state = FrameState("OPEN", closed=False, open=True, state_since=scene.t)
    saves = scene.run(policy, 3)
    assert reasons(saves) == ["move:arrive", "move:after"]


def test_motion_at_rest_is_capped(cfg):
    policy, scene = Policy(cfg, noon), Scene()
    scene.run(policy, 10)
    got = []
    for i in range(10):  # something moves every 10 s
        scene.grey[:, :] = 120
        scene.grey[20:60, 10 * i : 10 * i + 30] = 30
        got += reasons(scene.run(policy, 10))
    assert got.count("motion") == 3  # vision_motion_per_hour


def test_a_light_switching_on_is_not_motion(cfg):
    policy, scene = Policy(cfg, noon), Scene()
    scene.grey = (np.indices((72, 96)).sum(axis=0) % 50 + 60).astype(np.uint8)
    scene.run(policy, 10)
    scene.grey = scene.grey + 50  # everything brighter at once
    assert "motion" not in reasons(scene.run(policy, 5))


def test_labels_follow_the_reeds(cfg):
    policy, scene = Policy(cfg, noon), Scene()
    scene.run(policy, 5)
    assert policy.label(scene.frame())["label"] == "door_closed"
    scene.state = FrameState("OPENING", closed=False, open=False, state_since=scene.t)
    f = scene.frame()
    policy.feed(f)
    assert policy.label(f)["label"] == "ambiguous"  # the reed just let go
    scene.run(policy, 2)
    f = scene.frame()
    policy.feed(f)
    lab = policy.label(f)
    assert lab["label"] == "door_partial" and lab["direction"] == "up"
    scene.state = FrameState("OPEN", closed=False, open=True, state_since=scene.t)
    scene.run(policy, 2)
    assert policy.label(scene.frame())["label"] == "door_open"


def test_store_writes_jpeg_and_label_lines(cfg, tmp_path):
    store = Store(cfg, tmp_path)
    scene = Scene()
    f = scene.frame()
    path = store.save(Save(f, "baseline"), {"label": "door_closed"}, {"version": "x"})
    assert path.exists() and path.name.endswith("-baseline.jpg")
    [line] = (tmp_path / "labels").glob("*.jsonl")
    rec = json.loads(line.read_text())
    assert rec["label"] == "door_closed" and rec["reason"] == "baseline"
    assert rec["file"].endswith(path.name)


def test_eviction_takes_baseline_first(cfg, tmp_path):
    store = Store(cfg, tmp_path)
    scene = Scene()
    for reason in ("move", "baseline", "motion", "baseline", "night"):
        scene.grey = np.random.default_rng(scene.seq).integers(0, 255, (72, 96), np.uint8)
        store.save(Save(scene.frame(), reason), {}, {})
    sizes = {p.name: p.stat().st_size for p in tmp_path.glob("frames/*/*.jpg")}
    keep = sum(v for k, v in sizes.items() if "baseline" not in k)
    object.__setattr__(cfg, "vision_cap_gb", keep / 1e9)  # just room for the rest
    store._free = lambda: 1.0  # whatever this machine's disk is like
    store.evict()
    left = sorted(p.name.rsplit("-", 1)[-1] for p in tmp_path.glob("frames/*/*.jpg"))
    assert left == ["motion.jpg", "move.jpg", "night.jpg"]
