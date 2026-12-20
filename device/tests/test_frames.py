from __future__ import annotations

import os

import numpy as np
import pytest

from garaged.frames import FrameRing, FrameState


def grey(value: int, h: int = 72, w: int = 96) -> np.ndarray:
    return np.full((h, w), value, np.uint8)


@pytest.fixture
def ring(tmp_path):
    r = FrameRing.create(str(tmp_path / "ring"), 96, 72, slots=6)
    yield r
    r.close()


def write(ring, i: int, mono: float | None = None, state: str = "CLOSED") -> int:
    door = FrameState(state, closed=state == "CLOSED", open=False, state_since=100.0)
    return ring.write(grey(i % 256), door, mono if mono is not None else i * 0.2, 1000.0 + i)


def test_reader_sees_frames_and_metadata(ring, tmp_path):
    reader = FrameRing.open(str(tmp_path / "ring"))
    assert reader.newest() is None
    for i in range(1, 4):
        write(ring, i)
    f = reader.newest()
    assert f.seq == 3
    assert f.grey.shape == (72, 96) and f.grey[0, 0] == 3
    assert f.door == FrameState("CLOSED", True, False, 100.0, False)
    assert f.wall == pytest.approx(1003.0)
    assert f.meta()["reeds"] == {"closed": True, "open": False}


def test_frames_are_copies_not_views(ring, tmp_path):
    reader = FrameRing.open(str(tmp_path / "ring"))
    write(ring, 1)
    f = reader.newest()
    for i in range(2, 20):
        write(ring, i)  # the slot is overwritten
    assert f.grey[0, 0] == 1


def test_overwritten_frames_are_gone(ring):
    for i in range(1, 11):
        write(ring, i)
    assert ring.read(4) is None  # 6 slots: 5..10 left
    assert [f.seq for f in ring.history()] == [5, 6, 7, 8, 9, 10]
    assert [f.seq for f in ring.history(newer_than=8)] == [9, 10]


def test_a_slot_being_written_is_skipped(ring):
    import struct

    from garaged.frames import HEADER

    for i in range(1, 4):
        write(ring, i)
    off = HEADER.size + (3 % ring.slots) * ring.slot_size
    struct.pack_into("<Q", ring.mm, off, 0)  # what a reader sees mid-write
    assert ring.read(3) is None
    assert ring.newest().seq == 2


def test_pair_picks_about_half_a_second_back(ring):
    for i in range(1, 7):
        write(ring, i, mono=i * 0.2)  # 5 fps
    old, new = ring.pair(0.5)
    assert new.seq == 6
    assert old.seq == 3  # 0.6 s back: a 0.4/0.6 tie goes to the older one


def test_chain_steps_back_half_a_second_at_a_time(ring):
    for i in range(1, 7):
        write(ring, i, mono=i * 0.2)  # 5 fps
    chain = ring.chain(0.5, 3)
    assert [f.seq for f in chain] == [1, 3, 6]  # oldest first; 1 is the oldest left


def test_chain_is_shorter_when_the_ring_is(ring):
    for i in range(1, 5):
        write(ring, i, mono=i * 0.2)
    assert [f.seq for f in ring.chain(0.5, 3)] == [1, 4]


def test_observers_see_every_frame(ring):
    seen = []
    ring.observers.append(lambda grey, mono: seen.append((grey.shape, mono)))
    ring.observers.insert(0, lambda grey, mono: 1 / 0)  # a broken one changes nothing
    write(ring, 1, mono=1.5)
    assert seen == [((ring.height, ring.width), 1.5)]
    assert ring.newest().seq == 1


def test_pair_needs_a_recent_frame_and_an_old_enough_one(ring):
    write(ring, 1, mono=10.0)
    assert ring.pair(0.5, now=10.1) is None  # only one frame
    write(ring, 2, mono=10.1)
    assert ring.pair(0.5, now=10.2) is None  # nothing 0.3 s+ older
    write(ring, 3, mono=10.6)
    assert ring.pair(0.5, now=10.7) is not None
    assert ring.pair(0.5, now=12.0) is None  # the camera stalled


def test_open_refuses_other_files(tmp_path):
    bad = tmp_path / "bad"
    bad.write_bytes(b"x" * 200)
    with pytest.raises(ValueError):
        FrameRing.open(str(bad))


@pytest.mark.skipif(os.name != "posix", reason="file modes")
def test_ring_file_is_not_world_readable(ring, tmp_path):
    assert (tmp_path / "ring").stat().st_mode & 0o777 == 0o640
