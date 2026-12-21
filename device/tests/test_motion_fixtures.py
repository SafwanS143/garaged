"""Replay the recorded fixtures (scripts/motion_clips.py, docs/v2.md D2).

Door fixtures: one span of a real clip each, as 160x120 grey door crops and
the checks made from them (three crops ~0.5 s apart: oldest, old, new), all
labelled `moving` or `still`. Every moving check must come out moving and
every still one still, with the thresholds garaged ships with.

Blur fixtures: the reference region's sharpness over a whole clip (numbers,
no pictures) and the spans where the motor ran or didn't. In every `motor`
span the blur ratio must be under the threshold, in every `rest` span not.

pytest -s prints each fixture's closest call, so tuning drift shows.
Fixtures that show a person are in fixtures/motion/local (not in git); they
run where they exist.
"""

from __future__ import annotations

from pathlib import Path

import numpy as np
import pytest

from garaged.config import Config
from garaged.motion import Params, blur_ratio, check_crops

HERE = Path(__file__).parent / "fixtures" / "motion"
ALL = sorted(HERE.glob("*.npz")) + sorted((HERE / "local").glob("*.npz"))
DOOR = [p for p in ALL if not p.name.startswith("blur-")]
BLUR = [p for p in ALL if p.name.startswith("blur-")]
CFG = Config()
P = Params(
    door_roi=CFG.motion_door_roi,
    blur_ratio=CFG.motion_blur_ratio,
    travel_min=CFG.motion_travel_min,
    travel_lag_px=CFG.motion_travel_lag_px,
)


@pytest.mark.skipif(not DOOR, reason="no recorded fixtures")
@pytest.mark.parametrize("path", DOOR, ids=[p.stem for p in DOOR])
def test_recorded_door_checks(path):
    data = np.load(path)
    label = str(data["label"])
    crops = data["crops"]
    wrong, margins = [], []
    for (o, a, b), t in zip(data["checks"], data["t"], strict=True):
        r = check_crops(crops[a], crops[b], P, gap_s=0.5, door_o=crops[o])
        lag = abs(r.lag_px or 0.0)
        # How far the deciding score sits from its threshold (positive = right side).
        if label == "moving":
            margin = min(r.travel - P.travel_min, lag - P.travel_lag_px)
        else:
            margin = max(P.travel_min - r.travel, P.travel_lag_px - lag)
        margins.append(margin)
        if r.result != label:
            wrong.append(f"{t:.1f} s: {r.result} (travel {r.travel:.2f}, lag {r.lag_px:+.2f})")
    print(f"\n{path.stem}: {len(margins)} {label} checks, closest margin {min(margins):+.2f}")
    assert not wrong, f"{path.stem} ({label}): " + "; ".join(wrong)


@pytest.mark.skipif(not BLUR, reason="no recorded fixtures")
@pytest.mark.parametrize("path", BLUR, ids=[p.stem for p in BLUR])
def test_recorded_blur(path):
    data = np.load(path)
    t, sharp = data["t"], data["sharp"]
    wrong = []
    for (a, b), label, name in zip(data["spans"], data["labels"], data["names"], strict=True):
        ratios = []
        for i in np.nonzero((t >= a) & (t <= b))[0]:
            r = blur_ratio(t[: i + 1], sharp[: i + 1])
            if r is not None:
                ratios.append((float(t[i]), r))
        assert ratios, f"{name}: no samples"
        if label == "motor":
            bad = [(s, r) for s, r in ratios if r >= P.blur_ratio]
            closest = max(r for _, r in ratios)
        else:
            bad = [(s, r) for s, r in ratios if r < P.blur_ratio]
            closest = min(r for _, r in ratios)
        print(f"\n{name} ({label}): {len(ratios)} samples, closest {closest:.3f}")
        wrong += [f"{name} {s:.1f} s: {r:.3f}" for s, r in bad[:3]]
    assert not wrong, "; ".join(wrong)
