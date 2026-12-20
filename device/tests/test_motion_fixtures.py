"""Replay every recorded pair (door crops of real clips, docs/v2.md D2).

Each fixture is one span of a clip cut by scripts/motion_clips.py: pairs of
160x120 grey door crops, about 0.5 s apart, all labelled `moving` or
`still`. Every moving pair must come out moving and every still pair still,
with the thresholds garaged ships with. The output (pytest -s) prints each
span's closest call against the travel threshold, so tuning drift shows.
The reference region (camera shake) isn't in the fixtures: it shows the
garage, not just the door. Travel alone has to carry these.
"""

from __future__ import annotations

from pathlib import Path

import numpy as np
import pytest

from garaged.config import Config
from garaged.motion import Params, check_crops

FIXTURES = sorted((Path(__file__).parent / "fixtures" / "motion").glob("*.npz"))
CFG = Config()
P = Params(
    door_roi=CFG.motion_door_roi,
    travel_min=CFG.motion_travel_min,
    travel_lag_px=CFG.motion_travel_lag_px,
)


@pytest.mark.skipif(not FIXTURES, reason="no recorded fixtures yet")
@pytest.mark.parametrize("path", FIXTURES, ids=[p.stem for p in FIXTURES])
def test_recorded_pairs(path):
    data = np.load(path)
    label = str(data["label"])
    wrong, margins = [], []
    for old, new, t in zip(data["old"], data["new"], data["t"], strict=True):
        r = check_crops(old, new, None, None, P, gap_s=0.5)
        # How far the deciding score sits from its threshold (positive = right side).
        lag = abs(r.lag_px or 0.0)
        if label == "moving":
            margin = min(r.travel - P.travel_min, lag - P.travel_lag_px)
        else:
            margin = max(P.travel_min - r.travel, P.travel_lag_px - lag)
        margins.append(margin)
        if r.result != label:
            wrong.append(f"{t:.1f} s: {r.result} (travel {r.travel:.2f}, lag {r.lag_px:+.2f})")
    print(
        f"\n{path.stem}: {len(margins)} {label} pairs, closest margin {min(margins):+.2f} "
        f"({data['source']})"
    )
    assert not wrong, f"{path.stem} ({label}): " + "; ".join(wrong)
