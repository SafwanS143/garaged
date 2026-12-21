"""The frame bus: the camera's newest grey frames in a shared-memory ring.

garaged's always-on camera writes the grey (Y) plane of every lores frame
(960x720 by default) into a small ring of slots in a file on a RAM-backed
filesystem (/dev/shm/garaged-frames on the Pi). Three readers use it:

- the motion check, inside garaged (motion.py): the newest frame and the one
  about 0.5 s older, so a check costs no capture time;
- `garagectl frames record` and `garagectl roi`, run by the login user;
- garaged-vision, the frame collector (vision.py), a separate process with
  no GPIO and no network.

The file is `garaged:garaged-frames 0640`: readers get the frames and
nothing else (the control socket stays group `garaged`).

Readers never block the writer. Each slot is guarded by its sequence
number, written last: a reader reads it, copies the slot, and reads it
again; if it changed (the writer lapped the reader) the copy is thrown away.
That's enough here because a torn frame can only cost one check or one
saved image, never a press: the camera informs, it never decides.

Layout (little-endian):
    header, 64 bytes: magic, version, slots, width, height, slot size,
                      newest sequence number
    slots[slots], each SLOT_META bytes of metadata followed by width*height
                  bytes of grey pixels
"""

from __future__ import annotations

import contextlib
import logging
import mmap
import os
import struct
from dataclasses import dataclass
from pathlib import Path

import numpy as np

MAGIC = b"GRGFRAME"
VERSION = 1
# magic, version, slots, width, height, slot size, newest seq
HEADER = struct.Struct("<8sIIIIQQ24x")
NEWEST_OFF = 32  # where HEADER keeps the newest seq
SLOT_META = struct.Struct("<QQQIffBBBxd16x")
# seq, mono_ns, wall_ns, exposure_us, gain, lux, state, reeds, flags, state_since

# Door states, as stored in a slot (machine.DoorState values).
STATES = ("UNKNOWN", "CLOSED", "OPENING", "OPEN", "CLOSING", "PARTIAL", "FAULT")
FLAG_LIVE = 1  # someone was watching live video (15 fps instead of 5)

log = logging.getLogger(__name__)


@dataclass(frozen=True)
class FrameState:
    """What garaged knew about the door when the frame was taken."""

    state: str = "UNKNOWN"
    closed: bool = False  # CLOSED reed
    open: bool = False  # OPEN reed
    state_since: float = 0.0  # unix time the door entered `state`
    live: bool = False


@dataclass(frozen=True)
class Frame:
    seq: int
    mono: float  # time.monotonic() when the frame arrived, seconds
    wall: float  # unix time, seconds
    exposure_us: int
    gain: float
    lux: float
    door: FrameState
    grey: np.ndarray  # (height, width) uint8, a copy

    def meta(self) -> dict:
        d = self.door
        return {
            "seq": self.seq,
            "at": round(self.wall, 3),
            "exposure_us": self.exposure_us,
            "gain": round(self.gain, 2),
            "lux": round(self.lux, 1),
            "state": d.state,
            "reeds": {"closed": d.closed, "open": d.open},
            "state_since": round(d.state_since, 3),
            "live": d.live,
        }


def default_path() -> str:
    if os.path.isdir("/dev/shm"):
        return "/dev/shm/garaged-frames"
    import tempfile

    return str(Path(tempfile.gettempdir()) / "garaged-frames")


class FrameRing:
    """One mapping of the ring file: the writer (create) or a reader (open)."""

    def __init__(self, mm: mmap.mmap, path: str, writable: bool) -> None:
        magic, version, slots, width, height, slot_size, _ = HEADER.unpack_from(mm, 0)
        if magic != MAGIC or version != VERSION:
            mm.close()
            raise ValueError(f"{path} isn't a garaged frame ring (version {VERSION})")
        if slot_size != SLOT_META.size + width * height:
            mm.close()
            raise ValueError(f"{path} has a bad slot size")
        self.mm = mm
        self.path = path
        self.writable = writable
        self.slots = slots
        self.width = width
        self.height = height
        self.slot_size = slot_size
        self._seq = HEADER.unpack_from(mm, 0)[6]
        # The writer calls each of these with (grey, mono) after storing a
        # frame, on the camera's thread: garaged's blur history (motion.Blur).
        self.observers: list = []

    # -- set up ----------------------------------------------------------------------

    @classmethod
    def create(
        cls, path: str, width: int, height: int, slots: int = 24, group: str = ""
    ) -> FrameRing:
        """A new, empty ring (replacing any old file), readable by `group`."""
        if not (1 <= slots <= 256 and width > 0 and height > 0):
            raise ValueError("bad ring size")
        slot_size = SLOT_META.size + width * height
        size = HEADER.size + slots * slot_size
        tmp = f"{path}.new"
        with contextlib.suppress(FileNotFoundError):
            os.unlink(tmp)
        flags = os.O_RDWR | os.O_CREAT | os.O_EXCL | getattr(os, "O_BINARY", 0)
        fd = os.open(tmp, flags, 0o640)
        try:
            if group:
                _chgrp(fd, group)
            os.ftruncate(fd, size)
            os.write(fd, HEADER.pack(MAGIC, VERSION, slots, width, height, slot_size, 0))
        finally:
            os.close(fd)
        os.replace(tmp, path)  # readers never see a half-made file
        with open(path, "r+b") as f:
            mm = mmap.mmap(f.fileno(), size)
        return cls(mm, path, writable=True)

    @classmethod
    def open(cls, path: str) -> FrameRing:
        """Map an existing ring read-only."""
        with open(path, "rb") as f:
            mm = mmap.mmap(f.fileno(), 0, access=mmap.ACCESS_READ)
        if len(mm) < HEADER.size:
            mm.close()
            raise ValueError(f"{path} is too small to be a frame ring")
        return cls(mm, path, writable=False)

    def close(self) -> None:
        with contextlib.suppress(BufferError, ValueError):
            self.mm.close()

    # -- writer --------------------------------------------------------------------

    def write(
        self,
        grey: np.ndarray,
        door: FrameState,
        mono: float,
        wall: float,
        exposure_us: int = 0,
        gain: float = 0.0,
        lux: float = 0.0,
    ) -> int:
        """Store one frame (any (height, width) uint8 array, strided is fine).
        Called from the camera's thread only. Returns its sequence number."""
        seq = self._seq + 1
        off = HEADER.size + (seq % self.slots) * self.slot_size
        # Mark the slot as being written (seq 0), then pixels and meta, then
        # its real seq, then the header's newest seq.
        struct.pack_into("<Q", self.mm, off, 0)
        pixels = np.ndarray(
            (self.height, self.width), np.uint8, buffer=self.mm, offset=off + SLOT_META.size
        )
        pixels[...] = grey
        del pixels  # no exported buffer left on the mmap
        state = STATES.index(door.state) if door.state in STATES else 0
        reeds = int(door.closed) | int(door.open) << 1
        SLOT_META.pack_into(
            self.mm,
            off,
            0,
            int(mono * 1e9),
            int(wall * 1e9),
            max(0, min(int(exposure_us), 0xFFFFFFFF)),
            float(gain),
            float(lux),
            state,
            reeds,
            FLAG_LIVE if door.live else 0,
            float(door.state_since),
        )
        struct.pack_into("<Q", self.mm, off, seq)
        struct.pack_into("<Q", self.mm, NEWEST_OFF, seq)
        self._seq = seq
        for fn in self.observers:
            try:
                fn(grey, mono)
            except Exception:  # never let an observer stop the camera
                log.exception("frame observer failed")
        return seq

    # -- readers -------------------------------------------------------------------

    def newest_seq(self) -> int:
        return struct.unpack_from("<Q", self.mm, NEWEST_OFF)[0]

    def read(self, seq: int) -> Frame | None:
        """Frame `seq`, or None if it's gone (overwritten) or being written."""
        if seq <= 0:
            return None
        off = HEADER.size + (seq % self.slots) * self.slot_size
        if struct.unpack_from("<Q", self.mm, off)[0] != seq:
            return None
        meta = SLOT_META.unpack_from(self.mm, off)
        start = off + SLOT_META.size
        grey = np.frombuffer(self.mm, np.uint8, self.width * self.height, start).copy()
        if struct.unpack_from("<Q", self.mm, off)[0] != seq:
            return None  # lapped while copying
        _, mono_ns, wall_ns, exposure, gain, lux, state, reeds, flags, since = meta
        door = FrameState(
            state=STATES[state] if state < len(STATES) else "UNKNOWN",
            closed=bool(reeds & 1),
            open=bool(reeds & 2),
            state_since=since,
            live=bool(flags & FLAG_LIVE),
        )
        return Frame(
            seq,
            mono_ns / 1e9,
            wall_ns / 1e9,
            exposure,
            gain,
            lux,
            door,
            grey.reshape(self.height, self.width),
        )

    def newest(self) -> Frame | None:
        seq = self.newest_seq()
        for s in range(seq, max(0, seq - self.slots), -1):
            frame = self.read(s)
            if frame is not None:
                return frame
        return None

    def history(self, newer_than: int = 0) -> list[Frame]:
        """Every readable frame still in the ring with seq > newer_than, oldest first."""
        seq = self.newest_seq()
        frames = []
        for s in range(max(newer_than + 1, seq - self.slots + 1, 1), seq + 1):
            frame = self.read(s)
            if frame is not None:
                frames.append(frame)
        return frames

    def pair(self, gap_s: float = 0.5, max_age_s: float = 1.0, now: float | None = None):
        """The newest frame and the one closest to gap_s older than it. None
        if the newest is older than max_age_s (camera stalled) or there's no
        frame at least 60% of gap_s older."""
        chain = self.chain(gap_s, 2, max_age_s, now)
        return (chain[0], chain[1]) if chain else None

    def chain(
        self, gap_s: float = 0.5, count: int = 3, max_age_s: float = 1.0, now: float | None = None
    ) -> list[Frame] | None:
        """Up to `count` frames about gap_s apart, ending with the newest,
        oldest first: the motion check's frames. None unless there are at
        least two (see pair)."""
        newest = self.newest()
        if newest is None:
            return None
        if now is not None and now - newest.mono > max_age_s:
            return None
        chain = [newest]
        while len(chain) < count:
            older = self._back(chain[-1], gap_s, newest.seq)
            if older is None:
                break
            chain.append(older)
        return chain[::-1] if len(chain) >= 2 else None

    def _back(self, frame: Frame, gap_s: float, newest_seq: int) -> Frame | None:
        """The frame closest to gap_s older than `frame` (at least 60% of it)."""
        best = None
        for s in range(frame.seq - 1, max(0, newest_seq - self.slots), -1):
            older = self.read(s)
            if older is None:
                continue
            dt = frame.mono - older.mono
            if dt < 0.6 * gap_s:
                continue
            # On a tie (5 fps: 0.4 s or 0.6 s) take the older one: more travel to see.
            if best is None or abs(dt - gap_s) <= abs(frame.mono - best.mono - gap_s) + 1e-6:
                best = older
            if dt > 2 * gap_s:
                break
        return best


def _chgrp(fd: int, group: str) -> None:
    try:
        import grp  # not on Windows

        gid = grp.getgrnam(group).gr_gid
    except (ImportError, KeyError):
        return  # no such group (a laptop run): owner-only access
    os.fchown(fd, -1, gid)
