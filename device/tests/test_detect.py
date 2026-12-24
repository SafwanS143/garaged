"""The detector around the network: pinned files, input, boxes (detect.py)."""

from __future__ import annotations

import hashlib
from pathlib import Path

import numpy as np
import pytest

from garaged import detect
from garaged.detect import Detection, Detector, ModelError

WEIGHTS = Path(__file__).parents[2] / "ml" / "weights"


def answer(*boxes) -> np.ndarray:
    """A network answer: (kind's class, score, cx, cy, w, h) in input pixels."""
    out = np.zeros((84, 6300), np.float32)
    for i, (cls, score, *xywh) in enumerate(boxes):
        out[:4, i * 7] = xywh
        out[4 + cls, i * 7] = score
    return out


def test_boxes_become_detections_best_first():
    out = answer(
        (0, 0.6, 100, 100, 50, 100),
        (15, 0.9, 320, 240, 64, 48),
        (56, 0.99, 10, 10, 5, 5),
        (15, 0.05, 9, 9, 9, 9),
    )
    found = detect.parse(out, 640, 480)
    assert [(d.kind, d.score) for d in found] == [
        ("cat", 0.9),
        ("person", 0.6),
    ]  # no chair, no noise
    assert found[0].box == (0.45, 0.45, 0.55, 0.55)


def test_one_animal_is_one_box_whatever_its_kind():
    out = answer(
        (15, 0.8, 320, 240, 100, 80),
        (15, 0.7, 324, 242, 100, 80),
        (16, 0.75, 318, 240, 98, 82),
        (15, 0.6, 100, 100, 60, 60),
    )
    assert [(d.kind, d.score) for d in detect.parse(out, 640, 480)] == [("cat", 0.8), ("cat", 0.6)]


def test_an_unexpected_answer_is_an_error():
    with pytest.raises(ModelError):
        detect.parse(np.zeros((1, 300, 6)), 640, 480)


def test_the_floor_is_looked_at_again_at_full_size():
    seen = []

    def net(x):
        seen.append(x)
        return answer() if len(seen) == 1 else answer((15, 0.7, 320, 240, 64, 48))

    d = Detector(Path("m-640.param"), (1 / 3, 1 / 3, 1.0, 1.0), net=net)
    grey = np.zeros((720, 960), np.uint8)
    grey[240:, 320:] = np.arange(640) % 200  # detail that shrinking would blur
    found = d.run(grey)
    assert [x.shape for x in seen] == [(3, 480, 640)] * 2
    floor = detect.stretch(grey)[240:, 320:]
    assert np.array_equal(np.round(seen[1][0] * 255), floor)
    # The middle of the floor, in fractions of the whole frame.
    assert found == [Detection("cat", 0.7, (0.6333, 0.6333, 0.7, 0.7))]
    assert d.name == "m-640" and d.ms > 0


def test_stretch_uses_the_whole_scale_but_not_on_a_blank_frame():
    dim = np.tile(np.linspace(30, 90, 960), (720, 1)).astype(np.uint8)
    assert np.ptp(detect.stretch(dim)) == 255
    assert np.ptp(detect.stretch(np.full((720, 960), 40, np.uint8))) == 0


def test_only_the_pinned_file_is_loaded(tmp_path):
    f, sums = tmp_path / "m-640.param", tmp_path / "sums"
    f.write_bytes(b"network")
    sums.write_text(f"{hashlib.sha256(b'network').hexdigest()}  m-640.param\n")
    assert detect.verified(f, sums) == b"network"
    f.write_bytes(b"netw0rk")
    with pytest.raises(ModelError, match="SHA-256"):
        detect.verified(f, sums)
    with pytest.raises(ModelError, match="isn't in"):
        detect.verified(tmp_path / "other-640.param", sums)
    f.unlink()
    with pytest.raises(ModelError, match="can't read"):
        detect.verified(f, sums)


def test_the_repo_pins_a_network_and_its_weights():
    names = sorted(detect.pinned())
    assert [Path(n).suffix for n in names] == [".bin", ".param"]
    assert len({Path(n).stem for n in names}) == 1
    toml = (Path(__file__).parents[1] / "pi" / "garaged.toml").read_text(encoding="utf-8")
    assert f"/opt/garaged/models/{Path(names[0]).stem}.param" in toml


def test_the_real_model_runs():
    """Where the weights and ncnn are installed (the laptop); CI has neither."""
    pytest.importorskip("ncnn")
    param = WEIGHTS / f"{Path(min(detect.pinned())).stem}.param"
    if not param.exists():
        pytest.skip("no ml/weights: run ml/export.py")
    assert Detector(param).run(np.full((720, 960), 60, np.uint8)) == []
