"""How well does the model see cats in this garage? (docs/vision.md)

    python ml/evaluate.py real       the frames the Pi collected: the cats in
                                     ml/cat-frames.txt, against frames of
                                     people, moving doors and nothing at all
    python ml/evaluate.py movement   what wakes the night watch: how much of the
                                     picture changes with nothing there, and
                                     when a cat walks in
    python ml/evaluate.py pasted     cats cut out of COCO val2017 photos, turned
                                     grey, dimmed to the IR light's range and
                                     pasted on the floor of real night frames.
                                     Harder than real cats: small, odd angles

Frames come from scripts/frames-pull.sh, the model from ml/export.py, and both
go through the code the Pi runs (device/garaged/detect.py, watch.py). --cats is
a folder with cats.json (COCO "file", "bbox" and "seg" of whole cats) and img/.
Neither frames nor cats go in git. Every run stops after --seconds and says how
far it got.
"""

from __future__ import annotations

import argparse
import json
import random
import sys
import time
from functools import cache
from multiprocessing import Pool
from pathlib import Path

import numpy as np
from PIL import Image, ImageDraw, ImageFilter

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "device"))
from garaged import detect, watch  # noqa: E402

AT = (0.35, 0.5, 0.65)
FLOOR_ROI = (0.2917, 0.3333, 0.9583, 1.0)  # vision_floor_roi on the Pi
# The same floor without the things standing on it, in 960x720 pixels.
FLOOR = [(435, 255), (650, 300), (655, 430), (800, 460), (720, 570), (770, 700)]
FLOOR += [(215, 700), (310, 545), (480, 390)]


def load(path: Path) -> np.ndarray:
    return np.asarray(Image.open(path).convert("L"))


def moment(path: Path) -> str:
    return f"{path.parent.name}/{path.name[:6]}"


def with_cats() -> set[str]:
    lines = (ROOT / "ml" / "cat-frames.txt").read_text(encoding="utf-8").splitlines()
    return {x.strip() for x in lines if x.strip() and not x.startswith("#")}


# -- the model, one per process (NCNN's Python binding doesn't share threads) ----------


def start(model: Path, deadline: float) -> None:
    global detector, stop_at
    param, weights = model.read_bytes(), model.with_suffix(".bin").read_bytes()
    detector = detect.Detector(model, FLOOR_ROI, net=detect._open(param, weights, 2))
    stop_at = deadline


def look(job) -> tuple | None:
    """(tag, score of the best cat, in the right place if we know it)."""
    tag, what, box = job
    if time.time() > stop_at:
        return None
    found = detector.run(load(what) if isinstance(what, Path) else what)
    cats = [d for d in found if d.kind == "cat"]
    return tag, max((d.score for d in cats if not box or detect.iou(d.box, box) > 0.3), default=0.0)


def run(args, jobs: list) -> list[tuple]:
    with Pool(args.workers, start, (args.model, time.time() + args.seconds)) as pool:
        done = [r for r in pool.imap_unordered(look, jobs) if r]
    print(f"{args.model.stem}: {len(done)} of {len(jobs)} frames looked at")
    return done


# -- the three questions ---------------------------------------------------------------


def real(args) -> None:
    cats, files = with_cats(), sorted((args.frames / "frames").glob("*/*.jpg"))
    seen = [f for f in files if moment(f) in cats]
    # The ones where something moved, then one in 40 of the ones taken on a
    # timer: those are near copies of each other.
    rest = [f for f in files if moment(f) not in cats]
    moving = [f for f in rest if f.stem.endswith("-motion")]
    moving += [f for f in rest if f.stem.endswith("-move")][::4]
    timed = [f for f in rest if not f.stem.endswith(("-motion", "-move"))][::40]
    jobs = [(("cat", moment(f)), f, None) for f in seen]
    jobs += [(("none", moment(f)), f, None) for f in moving + timed]
    done = run(args, jobs)
    for tag, score in sorted(r for r in done if r[0][0] == "cat"):
        print(f"  cat at {tag[1]}: {score:.2f}")
    none = sorted(((s, tag[1]) for tag, s in done if tag[0] == "none"), reverse=True)
    alarms = ", ".join(f"{sum(s >= t for s, _ in none)} at {t}" for t in AT)
    print(f"  no cat in {len(none)} frames; false alarms: {alarms}")
    print(f"  highest without a cat: {none[:3]}")


def movement(args) -> None:
    files = sorted((args.frames / "frames").glob("*/*.jpg"))
    night = [f for f in files if f.stem.endswith("-night")]
    still = []
    for a, b in zip(night, night[1:], strict=False):  # a minute apart
        still.append(watch.moved(watch.blocks(load(b)), watch.blocks(load(a))))
    p50, p99 = np.percentile(still, (50, 99))
    print(f"nothing there, {len(still)} pairs: median {p50:.0f} blocks, 99% under {p99:.0f}")
    print(f"  would wake the watch: {sum(n >= watch.MOVED_BLOCKS for n in still)}")
    # Same visit, same light: the cat is all that moved.
    cats = [f for f in files if moment(f) in with_cats()]
    for a, b in zip(cats, cats[1:], strict=False):
        if moment(a)[:13] == moment(b)[:13]:
            n = watch.moved(watch.blocks(load(b)), watch.blocks(load(a)))
            print(f"  cat, {moment(a)} to {moment(b)}: {n} blocks (wakes at {watch.MOVED_BLOCKS})")


def pasted(args) -> None:
    rng = random.Random(16)
    nights = sorted((args.frames / "frames").glob("*/*-night.jpg"))
    cats = [cutout(c, args.cats) for c in json.loads((args.cats / "cats.json").read_text())]
    lengths = (150, 220)  # pixels; the real cats here are about 215
    jobs = [(n, *paste(load(rng.choice(nights)), cat, n, rng)) for cat in cats for n in lengths]
    done = run(args, jobs)
    for n in lengths:
        got = [s for tag, s in done if tag == n]
        rates = ", ".join(f"{np.mean([s >= t for s in got]):.0%} at {t}" for t in AT)
        print(f"  {n} px long: {len(got)} cats, found {rates}")


def cutout(cat: dict, folder: Path) -> tuple[Image.Image, Image.Image]:
    photo = Image.open(folder / "img" / cat["file"]).convert("L")
    mask = Image.new("L", photo.size)
    for poly in cat["seg"]:
        ImageDraw.Draw(mask).polygon(poly, fill=255)
    x, y, w, h = cat["bbox"]
    box = (int(x), int(y), int(x + w), int(y + h))
    return photo.crop(box), mask.crop(box)


@cache
def floor() -> tuple[np.ndarray, np.ndarray]:
    canvas = Image.new("1", (960, 720))
    ImageDraw.Draw(canvas).polygon(FLOOR, fill=1)
    return np.nonzero(np.asarray(canvas))


def paste(night: np.ndarray, cat, length: int, rng: random.Random):
    """The frame with the cat on its floor, and the cat's box in fractions."""
    scale = length / max(cat[0].size)
    size = tuple(max(8, round(n * scale)) for n in cat[0].size)
    angle, flip = rng.uniform(-30, 30), rng.random() < 0.5
    parts = []
    for im in cat:
        im = im.resize(size, Image.Resampling.LANCZOS)
        im = im.transpose(Image.Transpose.FLIP_LEFT_RIGHT) if flip else im
        parts.append(im.rotate(angle, expand=True, resample=Image.Resampling.BILINEAR))
    px = np.asarray(parts[0], float)
    m = np.asarray(parts[1].filter(ImageFilter.GaussianBlur(1)), float) / 255
    on = m > 0.5
    # IR range: the floor is about 50, light things in this picture reach ~110.
    px = (px - px[on].mean()) * rng.uniform(0.35, 0.6) + rng.uniform(32, 100)
    h, w = px.shape
    ys, xs = floor()
    k = rng.randrange(len(xs))
    x0, y0 = np.clip(xs[k] - w // 2, 0, 960 - w), np.clip(ys[k] - h // 2, 0, 720 - h)
    out = night.astype(float)
    part = out[y0 : y0 + h, x0 : x0 + w]
    out[y0 : y0 + h, x0 : x0 + w] = part * (1 - m) + px * m
    yy, xx = np.nonzero(on)
    box = (xx.min() + x0, yy.min() + y0, xx.max() + x0, yy.max() + y0)
    box = tuple(float(v / n) for v, n in zip(box, (960, 720, 960, 720), strict=True))
    return np.clip(out, 0, 255).astype(np.uint8), box


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("what", choices=["real", "movement", "pasted"])
    parser.add_argument("--model", type=Path, default=ROOT / "ml/weights/yolo26s-coco-640.param")
    parser.add_argument("--frames", type=Path, default=ROOT / "ml/data/frames")
    parser.add_argument("--cats", type=Path, default=ROOT / "ml/data/cats")
    parser.add_argument("--workers", type=int, default=3, help="processes, two threads each")
    parser.add_argument("--seconds", type=float, default=50)
    args = parser.parse_args()
    {"real": real, "movement": movement, "pasted": pasted}[args.what](args)


if __name__ == "__main__":
    main()
