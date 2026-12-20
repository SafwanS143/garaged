#!/usr/bin/env python3
"""Tune the motion check on recorded clips, and cut the test fixtures.

Clips come from `garagectl frames record` on the Pi (a folder of grey JPEGs
plus meta.jsonl). Copy them to the laptop first:

    ssh garage 'tar -C ~/clips -cf - <clip>' | tar -C clips -xf -

Then:

    python scripts/motion_clips.py scan clips/<clip> --door x0,y0,x1,y1 [--ref ...]
        every frame paired with the one ~0.5 s before it: result, scores,
        door state; a summary of where each signal sits for moving vs still
    python scripts/motion_clips.py fixtures clips/<clip> spans.txt --door ...
        cut door-region crops (grey, 160x120: decision D2) of the pairs in
        the spans listed, into device/tests/fixtures/motion/

spans.txt: one span per line, "<label> <from> <to> <name>", times as seconds
from the clip's start (scan prints them), label moving or still:

    still   12.0  30.0  closed-ir
    moving  41.5  52.0  opening-ir

Everything stays on the laptop except the fixtures, which show only the door.
"""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path

import numpy as np
from PIL import Image

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT / "device"))

from garaged.motion import DOOR_SIZE, Params, check_crops, crop, ref_size  # noqa: E402

FIXTURES = ROOT / "device" / "tests" / "fixtures" / "motion"
GAP_S = 0.5


def load(clip: Path) -> tuple[list[dict], callable]:
    metas = [json.loads(line) for line in (clip / "meta.jsonl").read_text().splitlines() if line]
    cache: dict[str, np.ndarray] = {}

    def grey(m: dict) -> np.ndarray:
        if m["file"] not in cache:
            cache[m["file"]] = np.asarray(Image.open(clip / m["file"]).convert("L"))
        return cache[m["file"]]

    return metas, grey


def pairs(metas: list[dict]):
    """(older index, newer index) for every frame with a frame ~GAP_S before it,
    chosen the way frames.FrameRing.pair does (ties go to the older one)."""
    for i, new in enumerate(metas):
        best = None
        for j in range(i - 1, -1, -1):
            dt = new["at"] - metas[j]["at"]
            if dt < 0.6 * GAP_S:
                continue
            if best is None or abs(dt - GAP_S) <= abs(new["at"] - metas[best]["at"] - GAP_S) + 1e-6:
                best = j
            if dt > 2 * GAP_S:
                break
        if best is not None:
            yield best, i


def parse_roi(text: str | None) -> tuple[float, ...]:
    if not text:
        return ()
    return tuple(float(v) for v in text.split(","))


def crops(grey_a, grey_b, p: Params):
    da, db = crop(grey_a, p.door_roi, DOOR_SIZE), crop(grey_b, p.door_roi, DOOR_SIZE)
    ra = rb = None
    if p.ref_roi:
        size = ref_size(p.ref_roi, (grey_a.shape[1], grey_a.shape[0]))
        ra, rb = crop(grey_a, p.ref_roi, size), crop(grey_b, p.ref_roi, size)
    return da, db, ra, rb


def scan(args) -> None:
    clip = Path(args.clip)
    metas, grey = load(clip)
    p = Params(door_roi=parse_roi(args.door), ref_roi=parse_roi(args.ref))
    t0 = metas[0]["at"]
    rows = []
    for j, i in pairs(metas):
        a, b = metas[j], metas[i]
        r = check_crops(*crops(grey(a), grey(b), p), p, gap_s=b["at"] - a["at"])
        rows.append((b["at"] - t0, b["state"], r))
        if args.every and len(rows) % args.every:
            continue
        mean = float(grey(b).mean())
        print(
            f"{b['at'] - t0:7.1f}s {b['state']:<8} {r.result:<11} "
            f"shake {r.shake_px if r.shake_px is not None else float('nan'):5.2f}  "
            f"travel {r.travel or 0:4.2f}  lag {r.lag_px or 0:+6.2f}  "
            f"lux {b['lux']:6.1f}  mean {mean:5.1f}  {r.reason}"
        )
    moving = [r for _, s, r in rows if s in ("OPENING", "CLOSING")]
    resting = [r for _, s, r in rows if s in ("CLOSED", "OPEN")]
    for name, rs in (("reed says moving", moving), ("reed says at an end", resting)):
        if not rs:
            continue
        shakes = [r.shake_px for r in rs if r.shake_px is not None]
        lags = [abs(r.lag_px or 0) for r in rs]
        n_moving = sum(r.result == "moving" for r in rs)
        print(
            f"\n{name}: {len(rs)} pairs, {n_moving} called moving; "
            f"|lag| median {np.median(lags):.2f} min {min(lags):.2f} max {max(lags):.2f}"
            + (
                f"; shake median {np.median(shakes):.2f} min {min(shakes):.2f} "
                f"max {max(shakes):.2f}"
                if shakes
                else ""
            )
        )


def fixtures(args) -> None:
    clip = Path(args.clip)
    metas, grey = load(clip)
    p = Params(door_roi=parse_roi(args.door))
    t0 = metas[0]["at"]
    spans = []
    for line in Path(args.spans).read_text().splitlines():
        line = line.split("#", 1)[0].strip()
        if line:
            label, a, b, name = line.split()
            spans.append((label, float(a), float(b), name))
    FIXTURES.mkdir(parents=True, exist_ok=True)
    for label, a, b, name in spans:
        assert label in ("moving", "still"), label
        olds, news, times = [], [], []
        for j, i in pairs(metas):
            t = metas[i]["at"] - t0
            if a <= t <= b:
                da, db, _, _ = crops(grey(metas[j]), grey(metas[i]), p)
                olds.append(da)
                news.append(db)
                times.append(round(t, 2))
        if not olds:
            print(f"{name}: no pairs in {a}-{b} s")
            continue
        out = FIXTURES / f"{name}.npz"
        np.savez_compressed(
            out,
            old=np.stack(olds),
            new=np.stack(news),
            t=np.array(times),
            label=np.array(label),
            source=np.array(f"{clip.name} {a}-{b} s"),
        )
        kb = out.stat().st_size // 1024
        print(f"{out.relative_to(ROOT)}: {len(olds)} {label} pairs ({kb} KB)")


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawTextHelpFormatter)
    sub = ap.add_subparsers(dest="cmd", required=True)
    s = sub.add_parser("scan")
    s.add_argument("clip")
    s.add_argument("--door", required=True)
    s.add_argument("--ref")
    s.add_argument("--every", type=int, default=1, help="print every Nth pair")
    f = sub.add_parser("fixtures")
    f.add_argument("clip")
    f.add_argument("spans")
    f.add_argument("--door", required=True)
    args = ap.parse_args()
    (scan if args.cmd == "scan" else fixtures)(args)


if __name__ == "__main__":
    main()
