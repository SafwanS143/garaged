"""The motion check on synthetic frames. Recorded fixtures (door crops of
real clips, docs/v2.md D2) are replayed in test_motion_fixtures.py."""

from __future__ import annotations

import numpy as np
import pytest

from garaged.motion import (
    BLUR_EVERY_S,
    DOOR_SIZE,
    Blur,
    Params,
    blur_ratio,
    check_crops,
    check_frames,
    crop,
    resize,
    sharpness,
)

H, W = 720, 960
P = Params(door_roi=(0.1, 0.0, 0.9, 0.4), ref_roi=(0.0, 0.5, 1.0, 1.0))


def scene(
    lift: float = 0.0,
    gain: float = 1.0,
    person: int | None = None,
    blurred: bool = False,
    seed: int = 0,
) -> np.ndarray:
    """A door (top 40%) whose panel edges move up by `lift` pixels, over
    clutter (bottom half). blurred: the opener vibrating (motor running)."""
    rng = np.random.default_rng(seed)
    y = np.arange(H, dtype=np.float32)[:, None]
    x = np.arange(W, dtype=np.float32)[None, :]
    door = 150 + 70 * (((y + lift) % 110) < 8) + 5 * np.sin(x / 50)
    clutter = 80 + 40 * np.sin(x / 17) * np.cos(y / 23) + 30 * ((x % 97) < 10)
    img = np.where(y < 0.4 * H, door, clutter) * gain
    if person is not None:
        img[100:700, person : person + 110] = 50
    img = img + 25 * ((x.astype(int) * 7 + y.astype(int) * 13) % 5 == 0)  # fine texture
    if blurred:
        img = (img + np.roll(img, 2, 0) + np.roll(img, 4, 0) + np.roll(img, 1, 1)) / 4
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
    ],
)
def test_synthetic_pairs(name, a, b, expected):
    r = check_frames(scene(**a), scene(**b), P, gap_s=0.5)
    assert r.result == expected, (name, r)


def test_travel_needs_the_pair_before_to_agree():
    lifts = (0, 14, 28)
    older, old, new = (scene(lift=v, seed=i) for i, v in enumerate(lifts))
    assert check_frames(old, new, P, older=older).result == "moving"
    # The pair before didn't move (someone stepped in front of the door once):
    still = scene(lift=14, seed=5)
    assert check_frames(old, new, P, older=still).result == "still"
    # ...or moved the other way:
    back = scene(lift=28, seed=6)
    assert check_frames(old, new, P, older=back).result == "still"


def test_blur_alone_says_moving_even_with_the_door_out_of_view():
    r = check_frames(scene(seed=1), scene(seed=2), P, blur=0.6)
    assert r.result == "moving" and r.reason == "blur"
    assert check_frames(scene(seed=1), scene(seed=2), P, blur=0.9).result == "still"


def test_blur_still_counts_when_the_door_is_too_dark_to_see():
    dark = np.full((H, W), 3, np.uint8)
    assert check_frames(dark, dark, P, blur=0.6).result == "moving"
    assert check_frames(dark, dark, P, blur=0.95).result == "unavailable"


def test_sharpness_drops_when_the_picture_blurs():
    sharp = sharpness(scene(seed=1), P.ref_roi)
    soft = sharpness(scene(blurred=True, seed=1), P.ref_roi)
    assert soft < 0.8 * sharp


def test_blur_ratio_compares_the_last_second_with_the_minutes_before():
    t = np.arange(0, 60, 0.2)
    v = np.full(len(t), 3.0)
    assert blur_ratio(t, v) == pytest.approx(1.0)
    v[t > 59] = 2.0  # the motor started a second ago
    assert blur_ratio(t, v) == pytest.approx(2 / 3)
    assert blur_ratio(t[:5], v[:5]) is None  # not enough baseline yet


def test_blur_history_samples_at_most_five_times_a_second():
    b = Blur(P.ref_roi)
    frame = scene(seed=1)
    for i in range(100):
        b.observe(frame, i * 0.05)  # 20 fps
    assert BLUR_EVERY_S <= 0.2
    assert len(b._samples) == 25  # every 4th frame: 0.2 s apart
    assert b.ratio(now=5.0) == pytest.approx(1.0)
    assert b.ratio(now=10.0) is None  # no frames for 5 s: the camera stalled


def test_blur_history_from_the_fake_garage():
    """A scene that blurs halfway (the motor starting) drops the ratio."""
    b = Blur(P.ref_roi)
    sharp, soft = scene(seed=1), scene(blurred=True, seed=1)
    for i in range(60):
        b.observe(sharp, i * 0.2)
    assert b.ratio() == pytest.approx(1.0, abs=0.02)
    for i in range(60, 66):
        b.observe(soft, i * 0.2)
    assert b.ratio() < P.blur_ratio


def test_a_black_frame_is_unavailable_not_still():
    dark = np.full((H, W), 3, np.uint8)
    r = check_frames(dark, dark, P)
    assert r.result == "unavailable"


def test_crops_replay_matches_frames():
    a, b = scene(seed=1), scene(lift=14, seed=2)
    whole = check_frames(a, b, Params(door_roi=P.door_roi))
    crops = check_crops(
        crop(a, P.door_roi, DOOR_SIZE), crop(b, P.door_roi, DOOR_SIZE), Params(door_roi=P.door_roi)
    )
    assert (whole.result, whole.travel, whole.lag_px) == (crops.result, crops.travel, crops.lag_px)


def test_check_is_fast():
    a, b = scene(seed=1), scene(lift=14, seed=2)
    c = scene(lift=28, seed=3)
    check_frames(b, c, P, older=a)  # warm up
    times = [check_frames(b, c, P, older=a).ms for _ in range(5)]
    assert min(times) < 50  # the budget on the Pi; a laptop is far under it
