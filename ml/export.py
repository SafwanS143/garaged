"""Export the night-detection model for the Pi (docs/vision.md).

Takes Ultralytics' pretrained YOLO26s (COCO: people, cats and 78 other
classes; no training of our own yet) and writes it in the formats the Pi can
run. The weights stay out of git: they're a release asset, and the Pi only
loads a file whose SHA-256 is in device/garaged/model.sha256.

    python -m venv .venv && .venv/bin/pip install -r ml/requirements.txt
    python ml/export.py                                 # what the Pi runs
    python ml/export.py --width 640 320 --format onnx ncnn    # for ml/bench.py

The camera is 4:3, so the input is too (640x480, not the usual padded
640x640): a quarter less work for the same picture.

AGPL-3.0, like the model and the rest of this repo.
"""

from __future__ import annotations

import argparse
import hashlib
import os
import shutil
from pathlib import Path


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--out", type=Path, default=Path("ml/weights"))
    parser.add_argument("--model", default="yolo26s", help="yolo26n, yolo26s or yolo26m")
    parser.add_argument("--width", type=int, nargs="+", default=[640])
    parser.add_argument("--format", nargs="+", default=["ncnn"], choices=["onnx", "ncnn"])
    args = parser.parse_args()
    out = args.out.resolve()
    out.mkdir(parents=True, exist_ok=True)
    os.chdir(out)  # Ultralytics downloads and writes next to the weights

    from ultralytics import YOLO

    for width in args.width:
        for fmt in args.format:
            extra = {"simplify": True, "opset": 17} if fmt == "onnx" else {}
            size = [width * 3 // 4, width]
            made = Path(YOLO(f"{args.model}.pt").export(format=fmt, imgsz=size, **extra))
            name = f"{args.model}-coco-{width}"
            if made.is_dir():  # NCNN: a network file and a weights file
                for ext in ("param", "bin"):
                    shutil.copyfile(made / f"model.ncnn.{ext}", out / f"{name}.{ext}")
                    show(out / f"{name}.{ext}")
                shutil.rmtree(made)
            else:
                os.replace(made, out / f"{name}.onnx")
                show(out / f"{name}.onnx")


def show(path: Path) -> None:
    digest = hashlib.sha256(path.read_bytes()).hexdigest()
    print(f"{digest}  {path.name}  ({path.stat().st_size / 1e6:.1f} MB)")


if __name__ == "__main__":
    main()
