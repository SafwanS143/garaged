#!/usr/bin/env python3
"""Tune the motion check on recorded clips, and cut the test fixtures.

Clips come from `garagectl frames record` on the Pi (a folder of grey JPEGs
plus meta.jsonl). Copy them to the laptop first (clips/ is in .gitignore):

    ssh garage 'tar -C ~/clips -cf - <clip>' | tar -C clips -xf -

Then:

    python scripts/motion_clips.py scan clips/<clip> --door x0,y0,x1,y1 --ref x0,y0,x1,y1
        every frame paired with the one ~0.5 s before it, run through the
        check exactly as garaged runs it (blur history included): result,
        scores, door state
    python scripts/motion_clips.py fixtures clips/<clip> spans.txt --door ... --ref ...
        cut the fixtures into device/tests/fixtures/motion/

spans.txt: one span per line, "<label> <from> <to> <name>", times as seconds
from the clip's start (scan prints them):

    moving  362.5 369.0  open-lights     door crops, the edge in view
    still   0     280    closed-ir       door crops, nothing moving
    motor   363.5 374.0  open-lights     blur: the motor running
    rest    0     280    closed-ir       blur: the motor off

moving/still spans become door-crop fixtures (grey, 160x120, the door only:
decision D2). motor/rest spans become one blur fixture per clip: the
sharpness numbers of the reference region, no pictures. Everything else
stays on the laptop.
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

from garaged.motion import (  # noqa: E402
    BLUR_EVERY_S,
    DOOR_SIZE,
    Params,
    blur_ratio,
    check_crops,
    crop,
    sharpness,
)

FIXTURES = ROOT / "device" / "tests" / "fixtures" / "motion"
GAP_S = 0.5


def load(clip: Path) -> list[dict]:
    return [json.loads(line) for line in (clip / "meta.jsonl").read_text().splitlines() if line]


def grey(clip: Path, m: dict) -> np.ndarray:
    return np.asarray(Image.open(clip / m["file"]).convert("L"))


def parse_roi(text: str | None) -> tuple[float, ...]:
    if not text:
        return ()
    return tuple(float(v) for v in text.split(","))


def walk(clip: Path, metas: list[dict], p: Params):
    """For every frame with one ~GAP_S before it (chosen as FrameRing.chain
    does: ties go to the older): (older meta, newer meta, oldest door crop
    or None, older door crop, newer door crop, blur samples so far as
    (times, values)). Frames are decoded once, in order, and fed to the blur
    history as the ring's writer would (at most one sample every
    BLUR_EVERY_S)."""
    crops: dict[int, np.ndarray] = {}
    bt: list[float] = []
    bv: list[float] = []
    last = -1e9
    for i, new in enumerate(metas):
        g = grey(clip, new)
        crops[i] = crop(g, p.door_roi, DOOR_SIZE)
        for k in [k for k in crops if k < i - 40]:
            del crops[k]
        if p.ref_roi and new["at"] - last >= BLUR_EVERY_S:
            last = new["at"]
            bt.append(new["at"])
            bv.append(sharpness(g, p.ref_roi))
        best = back(metas, i)
        if best is not None:
            oldest = back(metas, best)
            o = crops.get(oldest) if oldest is not None else None
            yield metas[best], new, o, crops[best], crops[i], (bt, bv)


def back(metas: list[dict], i: int) -> int | None:
    best = None
    for j in range(i - 1, max(-1, i - 40), -1):
        dt = metas[i]["at"] - metas[j]["at"]
        if dt < 0.6 * GAP_S:
            continue
        best_dt = metas[i]["at"] - metas[best]["at"] if best is not None else 0.0
        if best is None or abs(dt - GAP_S) <= abs(best_dt - GAP_S) + 1e-6:
            best = j
        if dt > 2 * GAP_S:
            break
    return best


def scan(args) -> None:
    clip = Path(args.clip)
    metas = load(clip)
    p = Params(door_roi=parse_roi(args.door), ref_roi=parse_roi(args.ref))
    t0 = metas[0]["at"]
    for n, (a, b, co, ca, cb, (bt, bv)) in enumerate(walk(clip, metas, p)):
        blur = blur_ratio(np.array(bt), np.array(bv)) if bt else None
        r = check_crops(ca, cb, p, gap_s=b["at"] - a["at"], blur=blur, door_o=co)
        if args.every and n % args.every:
            continue
        print(
            f"{b['at'] - t0:7.1f}s {b['state']:<8} {r.result:<11} "
            f"blur {r.blur if r.blur is not None else float('nan'):5.2f}  "
            f"travel {r.travel or 0:4.2f}  lag {r.lag_px or 0:+6.2f}  "
            f"lux {b['lux']:6.1f}  {r.reason}",
            flush=True,
        )


def fixtures(args) -> None:
    clip = Path(args.clip)
    metas = load(clip)
    p = Params(door_roi=parse_roi(args.door), ref_roi=parse_roi(args.ref))
    t0 = metas[0]["at"]
    spans = []
    for line in Path(args.spans).read_text().splitlines():
        line = line.split("#", 1)[0].strip()
        if line:
            label, a, b, name = line.split()
            assert label in ("moving", "still", "motor", "rest"), label
            spans.append((label, float(a), float(b), name))
    FIXTURES.mkdir(parents=True, exist_ok=True)
    # Each crop is stored once; a check is three indexes into them (oldest,
    # old, new), so a span of N frames costs N crops, not 3N.
    door = {s: ({}, [], []) for s in spans if s[0] in ("moving", "still")}
    bt: list[float] = []
    bv: list[float] = []
    for _, b, co, ca, cb, history in walk(clip, metas, p):
        bt, bv = history
        t = b["at"] - t0
        for s, (frames, checks, times) in door.items():
            if s[1] <= t <= s[2] and co is not None:
                # Keep the fixtures small: one still check a second, one
                # moving check every 0.3 s is plenty.
                every = args.still_every if s[0] == "still" else args.moving_every
                if times and t - times[-1] < every:
                    continue
                ids = []
                for crop_ in (co, ca, cb):
                    key = id(crop_)
                    if key not in frames:
                        frames[key] = (len(frames), crop_)
                    ids.append(frames[key][0])
                checks.append(ids)
                times.append(round(t, 2))
    for (label, a, b, name), (frames, checks, times) in door.items():
        if not checks:
            print(f"{name}: no pairs in {a}-{b} s")
            continue
        crops_ = [c for _, c in sorted(frames.values(), key=lambda v: v[0])]
        out = FIXTURES / f"{name}.npz"
        np.savez_compressed(
            out,
            crops=np.stack(crops_),
            checks=np.array(checks, dtype=np.int32),
            t=np.array(times),
            label=np.array(label),
            source=np.array(f"{clip.name} {a}-{b} s"),
        )
        kb = out.stat().st_size // 1024
        n = f"{len(checks)} {label} checks, {len(crops_)} crops"
        print(f"{out.relative_to(ROOT)}: {n} ({kb} KB)")
    blur_spans = [(label, a, b, name) for label, a, b, name in spans if label in ("motor", "rest")]
    if blur_spans and bt:
        out = FIXTURES / f"blur-{clip.name}.npz"
        np.savez_compressed(
            out,
            t=np.round(np.array(bt) - t0, 3),
            sharp=np.round(np.array(bv), 4),
            spans=np.array([(a, b) for _, a, b, _ in blur_spans]),
            labels=np.array([label for label, _, _, _ in blur_spans]),
            names=np.array([name for _, _, _, name in blur_spans]),
            source=np.array(clip.name),
        )
        print(f"{out.relative_to(ROOT)}: {len(bt)} sharpness samples, {len(blur_spans)} spans")


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawTextHelpFormatter)
    sub = ap.add_subparsers(dest="cmd", required=True)
    for name in ("scan", "fixtures"):
        s = sub.add_parser(name)
        s.add_argument("clip")
        if name == "fixtures":
            s.add_argument("spans")
        s.add_argument("--door", required=True)
        s.add_argument("--ref")
        if name == "scan":
            s.add_argument("--every", type=int, default=1, help="print every Nth pair")
        else:
            s.add_argument("--still-every", type=float, default=1.0, help="s between still checks")
            s.add_argument(
                "--moving-every", type=float, default=0.3, help="s between moving checks"
            )
    args = ap.parse_args()
    (scan if args.cmd == "scan" else fixtures)(args)


if __name__ == "__main__":
    main()
