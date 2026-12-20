"""Motion check: is the door moving right now? (docs/v2.md, section 1)

Runs only before a `press` while the door is PARTIAL or FAULT, where the
reeds can't tell whether someone just started it with the wall button. It
uses frames the always-on camera already has, so it costs no capture time.
Pure numpy.

Two signals, either one means `moving`:

1. Blur. The camera sits on the opener housing, which vibrates while the
   motor runs; at the long exposures of a garage (~66 ms) that blurs every
   frame. Garaged keeps the sharpness of a reference region outside the
   door (mean absolute Laplacian, full resolution, ~5 a second: Blur
   below). The median of the last second divided by the median of the 2
   minutes before it: below `blur_ratio`, the motor is running. This works
   for the whole run, even when the door's edge is above the picture.
   Measured on the real opener (Dec 20): median 0.72 (0.55-0.8) with the
   motor running, >= 0.83 for anything else (lights switching, people
   walking past, infrared).
2. Door travel. In the door region, each of a few vertical strips gives a
   row profile (the mean of each row). A moving sectional door shifts all
   its horizontal panel edges together, so every strip's profile shifts by
   the same few pixels. A person walking past changes a few strips, not
   most of them; a light switching on changes brightness, which the
   normalisation removes. Two pairs in a row (three frames, ~1 s) must
   agree on the direction: a person standing at the door can line up five
   strips for one pair, never for two. Needs the door's bottom edge in view.

What it can't see: the first 0.3-1.5 s of a run (measured Dec 20 on eight
runs, day and night: the travel signal needs two pairs, blur a median of
half a second of blurred frames), and with a run that starts less than a
minute after the last one, blur is weaker (the baseline still holds blurred
frames); the travel signal needs the door's edge in view.

The door region is cut out and scaled to DOOR_SIZE (160x120) first, as
uint8. That crop is all the travel signal sees, so the test fixtures (door
crops of recorded clips, docs/v2.md D2) replay it exactly; the blur fixtures
are the sharpness numbers alone, no pictures.

The camera informs; it never decides. A `moving` result only adds a warning
in the app, or a spoken refusal by voice.
"""

from __future__ import annotations

import threading
import time
from collections import deque
from dataclasses import asdict, dataclass

import numpy as np

DOOR_SIZE = (160, 120)  # width, height of the door crop
STRIPS = 8
MAX_LAG = 12  # rows of the 120-row crop: ~10% of the door in 0.5 s
MIN_CONTRAST = 3.0  # grey levels (std) below which a crop is too flat to judge
BLUR_BASE_S = 120.0  # the sharpness baseline: the 2 minutes before...
BLUR_NOW_S = 1.0  # ...the last second
BLUR_MIN_BASE = 10  # baseline samples needed (2 s of frames)
BLUR_EVERY_S = 0.18  # at most ~5 sharpness samples a second (live video runs 15 fps)


@dataclass(frozen=True)
class Params:
    door_roi: tuple[float, float, float, float]  # x0, y0, x1, y1 as fractions of the frame
    ref_roi: tuple[float, ...] = ()  # same, or () for no blur signal
    blur_ratio: float = 0.78  # sharpness now / baseline below this: motor running
    travel_min: float = 0.6  # fraction of strips that must agree on a shift (5 of 8)
    travel_lag_px: float = 1.0  # the shift they agree on must be at least this
    min_corr: float = 0.5  # a strip's profile must still match this well after the shift


@dataclass(frozen=True)
class Result:
    result: str  # still | moving | unavailable
    ms: float = 0.0  # time the check took
    blur: float | None = None  # sharpness now / baseline (1 = as sharp as usual)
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


# -- the check --------------------------------------------------------------------------


def check_frames(
    old: np.ndarray,
    new: np.ndarray,
    p: Params,
    gap_s: float | None = None,
    blur: float | None = None,
    older: np.ndarray | None = None,
) -> Result:
    """The check on full grey frames (oldest first: older, old, new), plus
    the blur ratio from Blur.ratio() if there is one. Without `older` the
    travel signal judges the one pair."""
    t0 = time.perf_counter()
    door_a, door_b = crop(old, p.door_roi, DOOR_SIZE), crop(new, p.door_roi, DOOR_SIZE)
    door_o = crop(older, p.door_roi, DOOR_SIZE) if older is not None else None
    r = check_crops(door_a, door_b, p, gap_s, blur, door_o)
    return Result(**{**asdict(r), "ms": (time.perf_counter() - t0) * 1000})


def check_crops(
    door_a: np.ndarray,
    door_b: np.ndarray,
    p: Params,
    gap_s: float | None = None,
    blur: float | None = None,
    door_o: np.ndarray | None = None,
) -> Result:
    """The check on already-cut door crops (uint8, door_o the oldest if
    there is one): what the fixtures replay."""
    t0 = time.perf_counter()

    def done(result: str, reason: str = "", **scores) -> Result:
        ms = (time.perf_counter() - t0) * 1000
        return Result(result, ms=ms, gap_s=gap_s, reason=reason, **scores)

    fired = []
    if blur is not None and blur < p.blur_ratio:
        fired.append("blur")
    if door_a.std() < MIN_CONTRAST or door_b.std() < MIN_CONTRAST:
        if fired:  # the door is too dark to see, but the motor is running
            return done("moving", "blur", blur=blur)
        return done("unavailable", "too dark to see the door", blur=blur)

    travel, lag = door_travel(door_a, door_b, p)
    if travel >= p.travel_min and abs(lag) >= p.travel_lag_px:
        if door_o is None or door_o.std() < MIN_CONTRAST:
            fired.append("travel")
        else:  # the pair before must have moved the same way
            t_o, lag_o = door_travel(door_o, door_a, p)
            if t_o >= p.travel_min and abs(lag_o) >= p.travel_lag_px and lag_o * lag > 0:
                fired.append("travel")
    scores = {"blur": blur, "travel": travel, "lag_px": lag}
    if fired:
        return done("moving", "+".join(fired), **scores)
    return done("still", **scores)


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


# -- blur -------------------------------------------------------------------------------


def sharpness(grey: np.ndarray, roi: tuple[float, ...]) -> float:
    """Mean absolute Laplacian of the region `roi` of a grey frame, at full
    resolution: fine detail, which vibration blur takes away first."""
    h, w = grey.shape
    x0, y0, x1, y1 = roi
    r = grey[int(round(y0 * h)) : int(round(y1 * h)), int(round(x0 * w)) : int(round(x1 * w))]
    r = r.astype(np.float32)
    lap = 4 * r[1:-1, 1:-1] - r[:-2, 1:-1] - r[2:, 1:-1] - r[1:-1, :-2] - r[1:-1, 2:]
    return float(np.abs(lap).mean())


def blur_ratio(
    times: np.ndarray, sharp: np.ndarray, base_s: float = BLUR_BASE_S, now_s: float = BLUR_NOW_S
) -> float | None:
    """Sharpness of the last `now_s` over that of the `base_s` before it
    (medians, so one odd frame doesn't move it), from samples (times in
    seconds, oldest first). None if there aren't enough samples."""
    if len(times) == 0:
        return None
    end = times[-1]
    recent = sharp[times > end - now_s]
    base = sharp[(times >= end - now_s - base_s) & (times <= end - now_s)]
    if len(recent) < 2 or len(base) < BLUR_MIN_BASE:
        return None
    b = float(np.median(base))
    return float(np.median(recent)) / b if b > 1e-6 else None


class Blur:
    """The sharpness history of the reference region. observe() is called
    by the frame ring's writer (the camera thread) for every frame; it
    measures at most one frame every BLUR_EVERY_S. ratio() is called by the
    check (the event loop)."""

    def __init__(self, roi: tuple[float, ...], keep_s: float = BLUR_BASE_S + BLUR_NOW_S) -> None:
        self.roi = roi
        self.keep_s = keep_s
        self._samples: deque[tuple[float, float]] = deque()
        self._lock = threading.Lock()
        self._last = -1e9

    def observe(self, grey: np.ndarray, mono: float) -> None:
        if not self.roi or mono - self._last < BLUR_EVERY_S:
            return
        self._last = mono
        s = sharpness(grey, self.roi)
        with self._lock:
            self._samples.append((mono, s))
            while self._samples and self._samples[0][0] < mono - self.keep_s - 1.0:
                self._samples.popleft()

    def ratio(self, now: float | None = None, max_age_s: float = 1.0) -> float | None:
        with self._lock:
            samples = list(self._samples)
        if not samples or (now is not None and now - samples[-1][0] > max_age_s):
            return None
        t = np.array([m for m, _ in samples])
        v = np.array([s for _, s in samples])
        return blur_ratio(t, v)


class Checker:
    """The check as garaged runs it: two frames from the ring and the blur
    ratio, then check_frames. `now` is the clock the ring's frames are
    stamped with."""

    def __init__(self, ring, p: Params, gap_s: float, now, blur: Blur | None = None) -> None:
        self.ring = ring  # frames.FrameRing, or None: camera off
        self.p = p
        self.gap_s = gap_s
        self._now = now
        self.blur = blur

    def check(self) -> Result:
        t0 = time.perf_counter()
        if self.ring is None:
            return Result("unavailable", reason="camera off")
        chain = self.ring.chain(self.gap_s, 3, max_age_s=1.0, now=self._now())
        if chain is None:
            ms = (time.perf_counter() - t0) * 1000
            return Result("unavailable", ms=ms, reason="no recent frames")
        older = chain[0].grey if len(chain) == 3 else None
        old, new = chain[-2], chain[-1]
        blur = self.blur.ratio(self._now()) if self.blur is not None else None
        r = check_frames(
            old.grey, new.grey, self.p, gap_s=new.mono - old.mono, blur=blur, older=older
        )
        return Result(**{**asdict(r), "ms": (time.perf_counter() - t0) * 1000})
