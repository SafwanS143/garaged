"""The motion check on synthetic frames. Recorded fixtures (door crops of
real clips, docs/v2.md D2) are replayed in test_motion_fixtures.py."""

from __future__ import annotations

import numpy as np
import pytest

from garaged.motion import DOOR_SIZE, Params, check_crops, check_frames, crop, resize

H, W = 720, 960
P = Params(door_roi=(0.1, 0.0, 0.9, 0.4), ref_roi=(0.0, 0.5, 1.0, 1.0))


def scene(
    lift: float = 0.0, dx: float = 0.0, gain: float = 1.0, person: int | None = None, seed: int = 0
) -> np.ndarray:
    """A door (top 40%) whose panel edges move up by `lift` pixels, over
    clutter (bottom half). dx shifts the whole picture (camera shake)."""
    rng = np.random.default_rng(seed)
    y = np.arange(H, dtype=np.float32)[:, None]
    x = np.arange(W, dtype=np.float32)[None, :] + dx
    door = 150 + 70 * (((y + lift) % 110) < 8) + 5 * np.sin(x / 50)
    clutter = 80 + 40 * np.sin(x / 17) * np.cos(y / 23) + 30 * ((x % 97) < 10)
    img = np.where(y < 0.4 * H, door, clutter) * gain
    if person is not None:
        img[100:700, person : person + 110] = 50
    img += rng.normal(0, 2.5, (H, W))
    return np.clip(img, 0, 255).astype(np.uint8)


def test_resize_is_an_area_average():
    img = np.arange(16, dtype=np.uint8).reshape(4, 4)
    assert resize(img, (2, 2)).tolist() == [[2, 4], [10, 12]]  # rint of 2.5 is 2 (even)


def test_crop_has_the_fixture_size():
    assert crop(scene(), P.door_roi, DOOR_SIZE).shape == (120, 160)


@pytest.mark.parametrize(
    ("name", "a", "b", "expected"),
    [
        ("still", dict(seed=1), dict(seed=2), "still"),
        ("door moving", dict(seed=1), dict(lift=14, seed=2), "moving"),
        ("door moving slowly", dict(seed=1), dict(lift=7, seed=2), "moving"),
        ("lights on", dict(seed=1), dict(gain=1.5, seed=2), "still"),
        ("person walking past", dict(seed=1), dict(person=420, seed=2), "still"),
        ("camera shaking", dict(seed=1), dict(dx=6, seed=2), "moving"),
    ],
)
def test_synthetic_pairs(name, a, b, expected):
    r = check_frames(scene(**a), scene(**b), P, gap_s=0.5)
    assert r.result == expected, (name, r)


def test_travel_alone_catches_a_moving_door_without_a_reference_region():
    p = Params(door_roi=P.door_roi)
    r = check_frames(scene(seed=1), scene(lift=14, seed=2), p)
    assert r.result == "moving" and r.reason == "travel"
    assert r.shake_px is None


def test_a_black_frame_is_unavailable_not_still():
    dark = np.full((H, W), 3, np.uint8)
    r = check_frames(dark, dark, P)
    assert r.result == "unavailable"


def test_crops_replay_matches_frames():
    a, b = scene(seed=1), scene(lift=14, seed=2)
    whole = check_frames(a, b, Params(door_roi=P.door_roi))
    crops = check_crops(
        crop(a, P.door_roi, DOOR_SIZE),
        crop(b, P.door_roi, DOOR_SIZE),
        None,
        None,
        Params(door_roi=P.door_roi),
    )
    assert (whole.result, whole.travel, whole.lag_px) == (crops.result, crops.travel, crops.lag_px)


def test_check_is_fast():
    a, b = scene(seed=1), scene(lift=14, seed=2)
    check_frames(a, b, P)  # warm up numpy's FFT
    times = [check_frames(a, b, P).ms for _ in range(5)]
    assert min(times) < 50  # the budget on the Pi; a laptop is far under it
