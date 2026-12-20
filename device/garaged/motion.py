"""Motion check: is the door moving right now? (docs/v2.md, section 1)

Runs only before a `press` while the door is PARTIAL or FAULT, where the
reeds can't tell whether someone just started it with the wall button. It
compares two frames from the ring, the newest and one about 0.5 s older,
so it costs no capture time. Pure numpy.

Two signals, either one means `moving`:

1. Shake. The camera sits on the opener housing, which shakes while the
   motor runs. The whole-image shift between the two frames is measured in
   a reference region outside the door (ceiling, walls) by
   cross-correlation. Above `shake_px`: the motor is running.
2. Door travel. In the door region, each of a few vertical strips gives a
   row profile (the mean of each row). A moving sectional door shifts all
   its horizontal panel edges together, so every strip's profile shifts by
   the same few pixels. A person walking past changes a few strips, not
   most of them; a light switching on changes brightness, which the
   normalisation removes.

The door region is cut out and scaled to DOOR_SIZE (160x120) first, as
uint8. That crop is all the travel signal sees, so the test fixtures (door
crops of recorded clips, docs/v2.md D2) replay the check exactly.

The camera informs; it never decides. A `moving` result only adds a warning
in the app, or a spoken refusal by voice.
"""

from __future__ import annotations

import time
from dataclasses import asdict, dataclass

import numpy as np

DOOR_SIZE = (160, 120)  # width, height of the door crop
REF_WIDTH = 160  # the reference crop keeps its aspect ratio at this width
STRIPS = 8
MAX_LAG = 12  # rows of the 120-row crop: ~10% of the door in 0.5 s
MIN_CONTRAST = 3.0  # grey levels (std) below which a crop is too flat to judge


@dataclass(frozen=True)
class Params:
    door_roi: tuple[float, float, float, float]  # x0, y0, x1, y1 as fractions of the frame
    ref_roi: tuple[float, ...] = ()  # same, or () for no shake signal
    shake_px: float = 0.6  # reference-crop pixels
    travel_min: float = 0.5  # fraction of strips that must agree on a shift
    travel_lag_px: float = 1.0  # the shift they agree on must be at least this
    min_corr: float = 0.5  # a strip's profile must still match this well after the shift


@dataclass(frozen=True)
class Result:
    result: str  # still | moving | unavailable
    ms: float = 0.0  # time the check took
    shake_px: float | None = None
    travel: float | None = None  # fraction of strips agreeing on one shift
    lag_px: float | None = None  # the shift they agree on (door-crop rows; + = down)
    gap_s: float | None = None  # time between the two frames
    reason: str = ""  # why unavailable, or which signal fired

    def to_dict(self) -> dict:
        return {k: (round(v, 3) if isinstance(v, float) else v) for k, v in asdict(self).items()}


# -- cropping ---------------------------------------------------------------------------


def crop(grey: np.ndarray, roi: tuple[float, ...], size: tuple[int, int]) -> np.ndarray:
    """The region `roi` (fractions x0, y0, x1, y1) of a grey frame, scaled by
    area averaging to `size` (width, height), as uint8."""
    h, w = grey.shape
    x0, y0, x1, y1 = roi
    c = grey[int(round(y0 * h)) : int(round(y1 * h)), int(round(x0 * w)) : int(round(x1 * w))]
    return resize(c, size)


def resize(img: np.ndarray, size: tuple[int, int]) -> np.ndarray:
    """Area-average `img` down to (width, height). Each output pixel is the
    mean of its block of input pixels (blocks differ by at most one pixel)."""
    ow, oh = size
    ih, iw = img.shape
    if ih < oh or iw < ow:
        raise ValueError(f"region {iw}x{ih} is smaller than {ow}x{oh}")
    rows = np.linspace(0, ih, oh + 1).astype(int)
    cols = np.linspace(0, iw, ow + 1).astype(int)
    acc = np.add.reduceat(img.astype(np.float32), rows[:-1], axis=0)
    acc = np.add.reduceat(acc, cols[:-1], axis=1)
    counts = np.outer(np.diff(rows), np.diff(cols)).astype(np.float32)
    return np.rint(acc / counts).astype(np.uint8)


def ref_size(roi: tuple[float, ...], frame: tuple[int, int]) -> tuple[int, int]:
    """Size of the reference crop: REF_WIDTH wide, the region's aspect ratio."""
    w, h = frame
    rw = (roi[2] - roi[0]) * w
    rh = (roi[3] - roi[1]) * h
    return REF_WIDTH, max(16, int(round(REF_WIDTH * rh / rw)))


# -- the check --------------------------------------------------------------------------


def check_frames(old: np.ndarray, new: np.ndarray, p: Params, gap_s: float | None = None) -> Result:
    """The check on two full grey frames (old first)."""
    t0 = time.perf_counter()
    door_a, door_b = crop(old, p.door_roi, DOOR_SIZE), crop(new, p.door_roi, DOOR_SIZE)
    ref_a = ref_b = None
    if p.ref_roi:
        size = ref_size(p.ref_roi, (old.shape[1], old.shape[0]))
        ref_a, ref_b = crop(old, p.ref_roi, size), crop(new, p.ref_roi, size)
    r = check_crops(door_a, door_b, ref_a, ref_b, p, gap_s)
    return Result(**{**asdict(r), "ms": (time.perf_counter() - t0) * 1000})


def check_crops(
    door_a: np.ndarray,
    door_b: np.ndarray,
    ref_a: np.ndarray | None,
    ref_b: np.ndarray | None,
    p: Params,
    gap_s: float | None = None,
) -> Result:
    """The check on already-cut crops (uint8): what the fixtures replay."""
    t0 = time.perf_counter()

    def done(result: str, reason: str = "", **scores) -> Result:
        ms = (time.perf_counter() - t0) * 1000
        return Result(result, ms=ms, gap_s=gap_s, reason=reason, **scores)

    if door_a.std() < MIN_CONTRAST or door_b.std() < MIN_CONTRAST:
        return done("unavailable", "too dark to see the door")

    shake = None
    if (
        ref_a is not None
        and ref_b is not None
        and ref_a.std() >= MIN_CONTRAST
        and ref_b.std() >= MIN_CONTRAST
    ):
        dx, dy = image_shift(ref_a, ref_b)
        shake = float(np.hypot(dx, dy))
    travel, lag = door_travel(door_a, door_b, p)

    scores = {"shake_px": shake, "travel": travel, "lag_px": lag}
    fired = []
    if shake is not None and shake >= p.shake_px:
        fired.append("shake")
    if travel >= p.travel_min and abs(lag) >= p.travel_lag_px:
        fired.append("travel")
    if fired:
        return done("moving", "+".join(fired), **scores)
    return done("still", **scores)


def _normalise(x: np.ndarray) -> np.ndarray:
    x = x.astype(np.float32)
    x -= x.mean()
    s = x.std()
    return x / s if s > 1e-6 else x


def image_shift(a: np.ndarray, b: np.ndarray) -> tuple[float, float]:
    """How far b is shifted from a (dx, dy in pixels): the peak of their
    cross-correlation, to a fraction of a pixel. A Hann window keeps the
    crop's edges out of it. Not whitened (phase correlation): with camera
    noise and little texture, whitening finds noise peaks."""
    h, w = a.shape
    win = np.outer(np.hanning(h), np.hanning(w)).astype(np.float32)
    fa = np.fft.rfft2(_normalise(a) * win)
    fb = np.fft.rfft2(_normalise(b) * win)
    corr = np.fft.irfft2(fb * np.conj(fa), s=(h, w))
    py, px = np.unravel_index(int(np.argmax(corr)), corr.shape)

    def sub(c_m: float, c_0: float, c_p: float) -> float:
        d = c_m - 2 * c_0 + c_p
        return 0.0 if abs(d) < 1e-12 else 0.5 * (c_m - c_p) / d

    dy = py + sub(corr[(py - 1) % h, px], corr[py, px], corr[(py + 1) % h, px])
    dx = px + sub(corr[py, (px - 1) % w], corr[py, px], corr[py, (px + 1) % w])
    if dy > h / 2:
        dy -= h
    if dx > w / 2:
        dx -= w
    return float(dx), float(dy)


def strip_profiles(door: np.ndarray) -> np.ndarray:
    """(STRIPS, rows-3): per vertical strip, the row-to-row change of the
    row means (the panel edges), normalised."""
    h, w = door.shape
    edges = np.linspace(0, w, STRIPS + 1).astype(int)
    prof = np.add.reduceat(door.astype(np.float32), edges[:-1], axis=1) / np.diff(edges)
    # Smooth a little down each column ("valid": no made-up edge at the
    # crop's top and bottom, which would pull every match towards no shift),
    # then take the vertical change.
    prof = 0.25 * prof[:-2] + 0.5 * prof[1:-1] + 0.25 * prof[2:]
    d = np.diff(prof, axis=0).T  # (STRIPS, h-1)
    d -= d.mean(axis=1, keepdims=True)
    d /= np.linalg.norm(d, axis=1, keepdims=True) + 1e-6
    return d


def door_travel(a: np.ndarray, b: np.ndarray, p: Params) -> tuple[float, float]:
    """(fraction of strips that moved by the same shift, that shift in rows)."""
    pa, pb = strip_profiles(a), strip_profiles(b)
    n = pa.shape[1]
    lags = np.arange(-MAX_LAG, MAX_LAG + 1)
    # corr[s, i]: strip s, b shifted by lags[i] against a, over the overlap.
    corr = np.empty((STRIPS, len(lags)), np.float32)
    for i, lag in enumerate(lags):
        if lag >= 0:
            x, y = pa[:, : n - lag], pb[:, lag:]
        else:
            x, y = pa[:, -lag:], pb[:, : n + lag]
        num = (x * y).sum(axis=1)
        den = np.sqrt((x * x).sum(axis=1) * (y * y).sum(axis=1)) + 1e-6
        corr[:, i] = num / den
    best = corr.argmax(axis=1)
    peak = corr[np.arange(STRIPS), best]
    shift = lags[best].astype(np.float32)
    # Sub-row peak where both neighbours exist.
    for s in range(STRIPS):
        i = best[s]
        if 0 < i < len(lags) - 1:
            c_m, c_0, c_p = corr[s, i - 1], corr[s, i], corr[s, i + 1]
            d = c_m - 2 * c_0 + c_p
            if abs(d) > 1e-9:
                shift[s] += 0.5 * (c_m - c_p) / d
    good = peak >= p.min_corr
    if not good.any():
        return 0.0, 0.0
    lag = float(np.median(shift[good]))
    agree = good & (np.abs(shift - lag) <= 1.0)
    return float(agree.sum()) / STRIPS, lag


class Checker:
    """The check as garaged runs it: two frames from the ring, then
    check_frames. `now` is the clock the ring's frames are stamped with."""

    def __init__(self, ring, p: Params, gap_s: float, now) -> None:
        self.ring = ring  # frames.FrameRing, or None: camera off
        self.p = p
        self.gap_s = gap_s
        self._now = now

    def check(self) -> Result:
        t0 = time.perf_counter()
        if self.ring is None:
            return Result("unavailable", reason="camera off")
        pair = self.ring.pair(self.gap_s, max_age_s=1.0, now=self._now())
        if pair is None:
            ms = (time.perf_counter() - t0) * 1000
            return Result("unavailable", ms=ms, reason="no recent frames")
        old, new = pair
        r = check_frames(old.grey, new.grey, self.p, gap_s=new.mono - old.mono)
        return Result(**{**asdict(r), "ms": (time.perf_counter() - t0) * 1000})
