"""The night watch end to end on the Pi: frames in, MQTT message out, and the
settings and status in between (vision.NightWatch, sightings.py, cloud.py)."""

from __future__ import annotations

import base64
import io
import json
import os
import time

import numpy as np
import pytest
from PIL import Image
from test_cloud import Cloud
from test_watch import CAT

from garaged import sightings, vision
from garaged.config import Config
from garaged.detect import ModelError
from garaged.frames import Frame, FrameState

T0 = 1_798_000_000.0
JPEG = base64.b64encode(b"\xff\xd8\xff\xe0 a photo").decode()
DOC = {
    "id": "d-1798000000000",
    "at": T0,
    "kind": "cat",
    "score": 0.8,
    "model": "m-640",
    "jpeg": JPEG,
}


class FakeDetector:
    name, ms = "m-640", 340.0

    def __init__(self, *_args) -> None:
        self.found = [CAT]

    def run(self, _grey):
        if isinstance(self.found, Exception):
            raise self.found
        return self.found


@pytest.fixture
def night(tmp_path):
    cfg = Config(
        vision_dir=str(tmp_path / "v"),
        vision_model="m-640.param",
        vision_settings=str(tmp_path / "settings.json"),
    )
    n = vision.NightWatch(cfg, vision.Store(cfg), FakeDetector)
    n.watch.local_time = lambda _t: time.struct_time((2026, 12, 24, 3, 0, 0, 3, 358, 0))
    assert n.status()["state"] == "off" and feed(n, 2) == 0  # until someone wants it
    sightings.save_settings(tmp_path / "settings.json", {"hours": ["02:00-04:00"]})
    n.refresh()
    return n


def feed(night, seconds: float, start: float = 0.0) -> int:
    grey = np.full((720, 960), 50, np.uint8)
    kept = 0
    for i in range(round(seconds * 5)):
        t = start + i / 5
        door = FrameState("CLOSED", closed=True)
        kept += night.feed(Frame(i + 1, t, T0 + t, 1, 1.0, 1.0, door, grey))
    return kept


def test_a_cat_becomes_one_message_with_its_photo(night):
    kept = feed(night, 30)
    files = list(night.outbox.glob("*.json"))
    assert len(files) == 1 and kept >= 2
    doc = sightings.check(json.loads(files[0].read_text()))
    img = Image.open(io.BytesIO(base64.b64decode(doc["jpeg"])))
    assert img.size == vision.PHOTO_SIZE and files[0].stat().st_size < sightings.MAX_MESSAGE
    lines = [json.loads(x) for x in next(night.log_dir.glob("*.jsonl")).read_text().splitlines()]
    assert lines[0]["found"][0]["kind"] == "cat" and lines[0]["why"] == "sweep"
    s = night.status()
    assert s["state"] == "watching" and s["cats"] == 1 and s["ms"] == 340


def test_the_busiest_photo_still_fits_a_message():
    noise = np.random.default_rng(1).integers(0, 255, (720, 960), np.uint8)
    assert (
        len(base64.b64encode(vision.photo(noise, (0.0, 0.0, 1.0, 1.0))))
        < sightings.MAX_MESSAGE - 500
    )


def test_a_failing_model_never_stops_the_collector(night):
    night.detector.found = RuntimeError("boom")
    assert feed(night, 2) == 0
    assert night.status() == {
        "state": "error",
        "looks": 1,
        "cats": 0,
        "since": round(T0),
        "error": "boom",
    }


def test_no_model_is_a_status_not_a_crash(tmp_path):
    def load(*_):
        raise ModelError("no such file")

    cfg = Config(vision_dir=str(tmp_path), vision_model="m-640.param")
    n = vision.NightWatch(cfg, vision.Store(cfg), load)
    assert n.status()["state"] == "error" and feed(n, 1) == 0
    off = Config(vision_dir=str(tmp_path))
    assert vision.NightWatch(off, vision.Store(off), load).status()["state"] == "off"


def test_settings_from_the_app_apply_without_a_restart(night, tmp_path):
    path = tmp_path / "settings.json"
    assert sightings.save_settings(path, {"hours": []})
    assert not sightings.save_settings(path, {"hours": []})  # no change
    night.refresh()
    assert night.status()["state"] == "off" and feed(night, 5) == 0
    sightings.save_settings(path, {"hours": ["12:00-13:00", "22:00-06:00"]})
    night.refresh()
    assert night.status()["state"] == "waiting"
    feed(night, 1)
    assert night.status()["state"] == "watching"


@pytest.mark.parametrize(
    "bad",
    [
        None,
        [],
        {},
        {"cats": True, "hours": "02:00-04:00"},  # 0.11's cloud
        {"hours": ["02:00-04:00", "all night"]},
        {"hours": [None]},
        {"cats": True},
    ],
)
def test_settings_that_make_no_sense_change_nothing(tmp_path, bad):
    assert not sightings.save_settings(tmp_path / "s.json", bad)
    assert not (tmp_path / "s.json").exists()


@pytest.mark.parametrize(
    "change",
    [
        {"id": "d-1"},
        {"id": "../x"},
        {"id": 5},
        {"kind": "person"},
        {"at": True},
        {"at": 1e300},
        {"score": 2},
        {"score": "1"},
        {"model": "a b"},
        {"jpeg": "not base64!"},
        {"jpeg": base64.b64encode(b"GIF89a").decode()},
        {"jpeg": None},
    ],
)
def test_a_bad_message_is_refused(change):
    with pytest.raises(ValueError):
        sightings.check(DOC | change)


def test_extra_fields_are_dropped():
    assert sightings.check(DOC | {"intent": "open"}) == DOC


# -- garaged's side ------------------------------------------------------------------------


@pytest.fixture
def link(make_rig, tmp_path):
    (tmp_path / "v").mkdir()
    return Cloud(make_rig(vision_dir=str(tmp_path / "v")))


def sent(link) -> list[dict]:
    return link.mqtt.on("garage/door-1/detections")


def put(tmp_path, link, n: int, **change) -> dict:
    at = round(link.now(), 3)
    doc = DOC | {"id": f"d-{1798000000000 + n}", "at": at} | change
    sightings.put(tmp_path / "v" / "outbox", doc)
    return doc


def test_garaged_publishes_each_cat_once(link, tmp_path):
    link.online()
    a = put(tmp_path, link, 1)
    link.rig.advance(10)
    b = put(tmp_path, link, 2)
    link.rig.advance(10)
    assert sent(link) == [a, b]


def test_a_cat_seen_offline_waits_for_the_connection(link, tmp_path):
    link.online()
    link.mqtt.drop()
    link.rig.advance(1)
    doc = put(tmp_path, link, 1)
    link.rig.advance(3600)
    assert sent(link) == []
    link.mqtt.connect()
    link.rig.advance(5)
    assert sent(link) == [doc]


def test_junk_in_the_outbox_is_skipped(link, tmp_path):
    link.online()
    box = tmp_path / "v" / "outbox"
    put(tmp_path, link, 1, at=link.now() - 2 * 86400)  # too old
    (box / "d-1798000000002.json").write_text("{")
    (box / "d-1798000000003.json").write_text("x" * (sightings.MAX_MESSAGE + 1))
    (box / "d-1798000000004.json").write_text(json.dumps(DOC))  # someone else's id
    (box / "d-1798000000005.json").mkdir()
    good = put(tmp_path, link, 6)
    link.rig.advance(10)
    assert sent(link) == [good]


def test_the_status_goes_into_the_shadows_health(tmp_path):
    f = tmp_path / "status.json"
    watch = {
        "state": "waiting",
        "looks": 121,
        "cats": 0,
        "since": 5,
        "ms": 340,
        "model": "m-640",
        "x": 1,
    }
    f.write_text(json.dumps({"at": 100.0, "watch": watch}))
    del watch["x"]
    assert sightings.health(f, 150) == {"vision": watch}
    assert sightings.health(f, 1000) == {"vision": {"state": "stopped"}}
    f.write_text("[]")
    assert sightings.health(f, 100) == {} == sightings.health(tmp_path / "none", 100)


def test_prune_keeps_a_day(tmp_path):
    old, new = (
        sightings.put(tmp_path, DOC),
        sightings.put(tmp_path, DOC | {"id": "d-1798000000001"}),
    )
    os.utime(old, (0, 0))
    sightings.prune(tmp_path, new.stat().st_mtime + 60)
    assert list(tmp_path.iterdir()) == [new]
