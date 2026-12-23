"""The object detector garaged-vision runs on night frames (docs/vision.md).

A stock YOLO26s (Ultralytics, COCO weights, AGPL-3.0) in NCNN on the Pi's
CPU: no training of ours, people and cats are already in its classes. NCNN is
about twice as fast as ONNX Runtime here.

Each frame is looked at twice: all of it, and the floor on its own, which the
network then sees at the camera's full resolution instead of shrunk to two
thirds. Cats that the first look misses, the second often finds.

The weights aren't in git. scripts/deploy.sh puts them on the Pi, and only
files whose SHA-256 is in model.sha256 (next to this module) are ever loaded.

The network answers with 6,300 candidate boxes, each with a score for each
of the 80 classes. parse() keeps the few that matter here and drops
overlapping boxes around the same thing (non-maximum suppression).
"""

from __future__ import annotations

import hashlib
import time
from dataclasses import dataclass
from pathlib import Path

import numpy as np

# The COCO classes worth knowing about in a garage at night. Only cats alert;
# the rest are logged, to learn what the stock model mixes up with what.
KINDS = {0: "person", 14: "bird", 15: "cat", 16: "dog", 21: "bear", 77: "teddy bear"}
CHECKSUMS = Path(__file__).with_name("model.sha256")
LOG_MIN = 0.10  # boxes below this score are noise
SAME = 0.5  # boxes overlapping more than this are the same thing


@dataclass(frozen=True)
class Detection:
    kind: str
    score: float
    box: tuple[float, float, float, float]  # x0, y0, x1, y1 as fractions of the frame

    def to_dict(self) -> dict:
        return {"kind": self.kind, "score": self.score, "box": list(self.box)}


class ModelError(Exception):
    """The model can't be used: missing, not the pinned file, or no runtime."""


def pinned(checksums: Path = CHECKSUMS) -> dict[str, str]:
    """{file name: sha256}, from a sha256sum-format file."""
    out = {}
    for line in checksums.read_text(encoding="utf-8").splitlines():
        digest, _, name = line.strip().partition("  ")
        if name:
            out[name] = digest
    return out


def verified(path: Path, checksums: Path = CHECKSUMS) -> bytes:
    """The file's bytes, if they're exactly the pinned ones. The caller loads
    these bytes, not the path, so the file can't change in between."""
    want = pinned(checksums).get(path.name)
    if want is None:
        raise ModelError(f"{path.name} isn't in {checksums.name}")
    try:
        data = path.read_bytes()
    except OSError as exc:
        raise ModelError(f"can't read the model: {exc}") from None
    if hashlib.sha256(data).hexdigest() != want:
        raise ModelError(f"{path} isn't the pinned file (SHA-256 differs)")
    return data


class Detector:
    """One loaded model. Not thread-safe; garaged-vision has one thread."""

    def __init__(self, param: Path, floor: tuple = (), threads: int = 2, net=None) -> None:
        """param: the .param file, named <model>-<input width>.param, with
        its .bin next to it. floor: x0, y0, x1, y1 as fractions of the frame,
        the part to look at again on its own; () = don't."""
        self.floor = floor
        self.name = param.stem
        self.width, self.height = input_size(param)
        self.net = net or _open(verified(param), verified(param.with_suffix(".bin")), threads)
        self.ms = 0.0  # the last frame's time, resize included

    def run(self, grey: np.ndarray) -> list[Detection]:
        """What's in a (height, width) uint8 frame, best first."""
        t0 = time.perf_counter()
        grey = stretch(grey)
        found = self._look(grey)
        if self.floor:
            h, w = grey.shape
            x0, y0, x1, y1 = (round(v * n) for v, n in zip(self.floor, (w, h, w, h), strict=True))
            for d in self._look(grey[y0:y1, x0:x1]):
                (a, b, c, e), dx, dy = d.box, (x1 - x0) / w, (y1 - y0) / h
                box = (x0 / w + a * dx, y0 / h + b * dy, x0 / w + c * dx, y0 / h + e * dy)
                found.append(Detection(d.kind, d.score, tuple(round(v, 4) for v in box)))
            found = distinct(found)
        self.ms = (time.perf_counter() - t0) * 1000
        return found

    def _look(self, grey: np.ndarray) -> list[Detection]:
        return parse(self.net(prepare(grey, self.width, self.height)), self.width, self.height)


def input_size(param: Path) -> tuple[int, int]:
    """The width in the name, and 3/4 of it rounded up to the 32 pixels the
    network works in."""
    try:
        width = int(param.stem.rsplit("-", 1)[1])
    except (IndexError, ValueError):
        raise ModelError(f"{param.name} should end in its input width, like -640") from None
    return width, -(-width * 3 // 4 // 32) * 32


def _open(param: bytes, weights: bytes, threads: int):
    """The network as a function: (3, height, width) in, (84, n) out."""
    try:
        import ncnn
    except ImportError as exc:
        raise ModelError(f"ncnn isn't installed: {exc}") from None
    net = ncnn.Net()
    net.opt.use_vulkan_compute = False
    net.opt.num_threads = threads
    if net.load_param_mem(param.decode()) != 0:
        raise ModelError("ncnn can't read the network file")
    net.load_model_mem(weights)

    def run(x: np.ndarray) -> np.ndarray:
        _ = weights  # ncnn reads the weights in place: keep them alive with the net
        ex = net.create_extractor()
        ex.input("in0", ncnn.Mat(x))
        code, out = ex.extract("out0")
        if code != 0:
            raise ModelError(f"ncnn failed on a frame ({code})")
        return np.array(out)

    return run


def prepare(grey: np.ndarray, width: int, height: int) -> np.ndarray:
    """A grey frame as the network's input: resized, 0-1, the same plane for
    red, green and blue. The camera's 4:3 matches the input's, so nothing is
    padded or stretched."""
    from PIL import Image

    if grey.shape != (height, width):
        grey = np.asarray(Image.fromarray(grey).resize((width, height), Image.Resampling.BILINEAR))
    plane = grey.astype(np.float32) / 255.0
    return np.broadcast_to(plane, (3, height, width)).copy()


def stretch(grey: np.ndarray) -> np.ndarray:
    """Night frames only use about a third of the grey scale (the IR light is
    dim): spread the middle 98% of the pixels over all of it."""
    lo, hi = np.percentile(grey[::8, ::8], (1, 99))
    gain = 255.0 / max(hi - lo, 32.0)  # an almost blank frame: don't amplify noise
    return np.clip((grey.astype(np.float32) - lo) * gain, 0, 255).astype(np.uint8)


def parse(out: np.ndarray, width: int, height: int) -> list[Detection]:
    """The network's (4 + 80, n) answer (centre x, centre y, width, height,
    then a score per class) as detections of the KINDS."""
    if out.ndim != 2 or out.shape[0] != 84:
        raise ModelError(f"unexpected answer from the network: {out.shape}")
    classes = list(KINDS)
    scores = out[[4 + c for c in classes]]
    kind, score = scores.argmax(axis=0), scores.max(axis=0)
    keep = np.flatnonzero(score >= LOG_MIN)
    keep = keep[np.argsort(-score[keep])]
    cx, cy, w, h = out[:4, keep]
    boxes = np.stack([cx - w / 2, cy - h / 2, cx + w / 2, cy + h / 2], axis=1)
    boxes = np.clip(boxes / [width, height, width, height], 0, 1)
    found = []
    for (x0, y0, x1, y1), i in zip(boxes.round(4).tolist(), keep, strict=True):
        if x1 > x0 and y1 > y0:
            kind_name = KINDS[classes[kind[i]]]
            found.append(Detection(kind_name, round(float(score[i]), 3), (x0, y0, x1, y1)))
    return distinct(found)


def distinct(found: list[Detection]) -> list[Detection]:
    """Best first, without the weaker boxes around the same thing, whatever
    their kind: one animal seen as both cat and dog is one box."""
    out: list[Detection] = []
    for d in sorted(found, key=lambda d: -d.score):
        if all(iou(d.box, o.box) <= SAME for o in out):
            out.append(d)
    return out


def iou(a: tuple, b: tuple) -> float:
    """How much two boxes overlap, 0-1 (intersection over union)."""
    w = min(a[2], b[2]) - max(a[0], b[0])
    h = min(a[3], b[3]) - max(a[1], b[1])
    if w <= 0 or h <= 0:
        return 0.0
    both = w * h
    return both / ((a[2] - a[0]) * (a[3] - a[1]) + (b[2] - b[0]) * (b[3] - b[1]) - both)
