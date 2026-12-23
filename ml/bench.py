"""Time the exported models on the Pi: ms per frame, ONNX against NCNN.

    python bench.py FOLDER [--seconds 6] [--threads 2 4]

FOLDER holds yolo26n-coco-<width>.onnx and .param/.bin (ml/export.py --width
640 320 --format onnx ncnn). Copy it and this file to the Pi and run it there
with onnxruntime and ncnn installed (docs/vision.md has the numbers). Stands
alone: only numpy and the two runtimes.
"""

from __future__ import annotations

import argparse
import resource
import time
from pathlib import Path

import numpy as np


def onnx(path: Path, threads: int):
    import onnxruntime as ort

    opts = ort.SessionOptions()
    opts.intra_op_num_threads = threads
    opts.add_session_config_entry("session.intra_op.allow_spinning", "0")
    s = ort.InferenceSession(path, opts, providers=["CPUExecutionProvider"])
    spec = s.get_inputs()[0]
    x = np.random.default_rng(1).random(spec.shape, np.float32)
    return lambda: s.run(None, {spec.name: x})


def ncnn(path: Path, threads: int):
    import ncnn as nc

    net = nc.Net()
    net.opt.num_threads = threads
    net.load_param(str(path))
    net.load_model(str(path.with_suffix(".bin")))
    width = int(path.stem.rsplit("-", 1)[1])
    height = -(-width * 3 // 4 // 32) * 32
    x = np.random.default_rng(1).random((3, height, width), np.float32)

    def run():
        ex = net.create_extractor()
        ex.input("in0", nc.Mat(x))
        return np.array(ex.extract("out0")[1])

    return run


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("folder", type=Path)
    parser.add_argument("--seconds", type=float, default=6)
    parser.add_argument("--threads", type=int, nargs="+", default=[2, 4])
    args = parser.parse_args()
    print(f"{'model':<28}{'threads':>8}{'median ms':>11}{'p95 ms':>8}{'CPU ms':>8}{'frames':>8}")
    for path in sorted(args.folder.glob("*.onnx")) + sorted(args.folder.glob("*.param")):
        for threads in args.threads:
            run = (onnx if path.suffix == ".onnx" else ncnn)(path, threads)
            for _ in range(3):
                run()
            times, cpu0, end = [], time.process_time(), time.perf_counter() + args.seconds
            while time.perf_counter() < end:
                t0 = time.perf_counter()
                run()
                times.append((time.perf_counter() - t0) * 1000)
            cpu = (time.process_time() - cpu0) * 1000 / len(times)
            mid, high = np.percentile(times, (50, 95))
            row = f"{mid:>11.0f}{high:>8.0f}{cpu:>8.0f}{len(times):>8}"
            print(f"{path.name:<28}{threads:>8}{row}")
    peak = resource.getrusage(resource.RUSAGE_SELF).ru_maxrss / 1024
    print(f"peak memory {peak:.0f} MB (every model loaded)")


if __name__ == "__main__":
    main()
