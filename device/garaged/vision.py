"""garaged-vision: the frame collector (docs/v2.md, section 2) and the night
watch for cats (docs/vision.md).

A separate process with its own user, no GPIO, no camera device and no
network (systemd: PrivateNetwork). It reads the frame ring garaged writes
(frames.py) and saves the frames worth keeping as grey JPEGs, each with a
label taken from the reeds, so the door-state model (session 18) trains on
weeks of self-labelled frames. A crash here can't touch the door.

What it keeps:

| why       | when                                                         |
| baseline  | one frame every vision_baseline_s (5 min), whatever happens  |
| move      | 1 s before a move starts, 1/s while moving, on arrival, 2 s after |
| night     | one a minute in the vision_night window (02:00-06:00)         |
| motion    | something changed in the picture while the door was at rest   |
|           | (a person, a cat, a light), at most vision_motion_per_hour   |
| cat       | the night watch saw a cat                                     |

Each day gets a folder of JPEGs and a labels file:

    <vision_dir>/frames/2026-12-20/161530-00004512-baseline.jpg
    <vision_dir>/labels/2026-12-20.jsonl   one JSON object per frame

Labels: the OPEN reed means door_open, the CLOSED reed door_closed, neither
(more than 1 s from a reed edge) door_partial; within 1 s of an edge,
ambiguous. Past vision_cap_gb (or with less than vision_min_free of the
card free) the oldest frames go, baseline first, then night, then motion,
moves and cats.

The night watch (NightWatch) is optional: without a usable model the
collector carries on, and the reason is in status.json and the app.

Files are 0640, group garaged-frames: the login user can read them;
scripts/frames-pull.sh copies them to the laptop. They never go to git or
AWS, except the one photo of a cat that goes with its notification.
"""

from __future__ import annotations

import argparse
import base64
import contextlib
import io
import json
import logging
import os
import shutil
import sys
import time
from collections import Counter, deque
from dataclasses import dataclass
from pathlib import Path

import numpy as np

from . import __version__, config, sightings
from .detect import Detection, Detector
from .frames import Frame, FrameRing
from .hours import Hours
from .watch import Sighting, Watch

log = logging.getLogger("garaged.vision")

POLL_S = 0.1
REOPEN_S = 5.0  # check this often whether garaged made a new ring (it restarted)
EVICT_EVERY_S = 600.0
STATUS_EVERY_S = 60.0
EDGE_S = 1.0  # frames this close to a reed edge are labelled ambiguous
MOTION_GAP_S = 5.0  # at least this between two motion frames
MOTION_FRACTION = 0.02  # of pixels changed by more than MOTION_LEVEL
MOTION_LEVEL = 25
MOVING = ("OPENING", "CLOSING")
# Eviction order: the first kind goes first.
KEEP_ORDER = ("baseline", "night", "motion", "move", "cat")


@dataclass
class Save:
    frame: Frame
    reason: str  # baseline | move | night | motion | cat
    phase: str = ""  # for moves: before | travel | arrive | after


class Policy:
    """Which frames to keep. Pure: fed frames in order, returns what to save."""

    def __init__(self, cfg: config.Config, local_time=time.localtime) -> None:
        self.cfg = cfg
        self.local_time = local_time
        start, end = cfg.vision_night.split("-")
        self.night = (_minutes(start), _minutes(end))
        self.recent: deque[Frame] = deque()  # the last ~3 s, for "1 s before"
        self.state: str | None = None
        self.reeds: tuple[bool, bool] | None = None
        self.last_edge: float | None = None  # wall time the reeds last changed
        self.direction = ""  # up | down: the last move
        self.next_baseline = 0.0
        self.next_night = 0.0
        self.next_travel: float | None = None
        self.after_at: float | None = None
        self.small_ref: deque[tuple[float, np.ndarray]] = deque()
        self.motion_times: deque[float] = deque()
        self.last_motion = 0.0

    def feed(self, f: Frame) -> list[Save]:
        out: list[Save] = []
        t = f.wall
        self.recent.append(f)
        while self.recent and t - self.recent[0].wall > 3.0:
            self.recent.popleft()

        reeds = (f.door.closed, f.door.open)
        if self.reeds is None:
            self.last_edge = f.door.state_since or None
        elif reeds != self.reeds:
            self.last_edge = t
        self.reeds = reeds

        state = f.door.state
        if self.state is not None and state != self.state:
            if state in MOVING and self.state not in MOVING:
                self.direction = "up" if state == "OPENING" else "down"
                before = self._frame_at(t - 1.0)
                if before is not None:
                    out.append(Save(before, "move", "before"))
                self.next_travel = t  # this frame is the first travel frame
            elif state not in MOVING and self.state in MOVING:
                out.append(Save(f, "move", "arrive"))
                self.next_travel = None
                self.after_at = t + 2.0
        self.state = state

        if self.next_travel is not None and t >= self.next_travel:
            out.append(Save(f, "move", "travel"))
            self.next_travel = t + 1.0
        if self.after_at is not None and t >= self.after_at:
            out.append(Save(f, "move", "after"))
            self.after_at = None

        if t >= self.next_baseline:
            out.append(Save(f, "baseline"))
            self.next_baseline = t + self.cfg.vision_baseline_s
        if self._in_night(t) and t >= self.next_night:
            out.append(Save(f, "night"))
            self.next_night = t + self.cfg.vision_night_s
        at_rest = state not in MOVING and self.next_travel is None and self.after_at is None
        if at_rest and self._motion(f):
            out.append(Save(f, "motion"))

        # One frame may qualify twice (a baseline that's also an arrival): keep one.
        seen, unique = set(), []
        for s in out:
            if s.frame.seq not in seen:
                seen.add(s.frame.seq)
                unique.append(s)
        return unique

    def label(self, f: Frame) -> dict:
        d = f.door
        since_edge = f.wall - self.last_edge if self.last_edge else None
        if since_edge is not None and since_edge < EDGE_S:
            door = "ambiguous"
        elif d.open and not d.closed:
            door = "door_open"
        elif d.closed and not d.open:
            door = "door_closed"
        elif not d.open and not d.closed:
            door = "door_partial"
        else:
            door = "ambiguous"  # both reeds: a sensor fault
        return {
            "label": door,
            "state": d.state,
            "reeds": {"closed": d.closed, "open": d.open},
            "since_edge_s": round(since_edge, 2) if since_edge is not None else None,
            "direction": self.direction or None,
            "lux": round(f.lux, 1),
            "exposure_us": f.exposure_us,
            "gain": round(f.gain, 2),
            # A guess: the IR light switches on in the dark, and at night
            # the camera reports low lux with high gain.
            "ir": f.lux < 20,
            "live": d.live,
        }

    # -- helpers -------------------------------------------------------------------

    def _frame_at(self, t: float) -> Frame | None:
        best = None
        for f in self.recent:
            if best is None or abs(f.wall - t) < abs(best.wall - t):
                best = f
        return best

    def _in_night(self, t: float) -> bool:
        lt = self.local_time(t)
        m = lt.tm_hour * 60 + lt.tm_min
        start, end = self.night
        return start <= m < end if start <= end else (m >= start or m < end)

    def _motion(self, f: Frame) -> bool:
        """Did the picture change in the last second (door at rest)? On a
        small copy, with each frame's median taken out, so a light switching
        on changes little; capped per hour."""
        small = f.grey[::12, ::12].astype(np.int16)
        small -= int(np.median(small))
        t = f.wall
        self.small_ref.append((t, small))
        while len(self.small_ref) > 1 and t - self.small_ref[1][0] >= 1.0:
            self.small_ref.popleft()
        ref_t, ref = self.small_ref[0]
        if t - ref_t < 0.8 or ref.shape != small.shape:
            return False
        changed = float(np.mean(np.abs(small - ref) > MOTION_LEVEL))
        if changed < MOTION_FRACTION or t - self.last_motion < MOTION_GAP_S:
            return False
        while self.motion_times and t - self.motion_times[0] > 3600:
            self.motion_times.popleft()
        if len(self.motion_times) >= self.cfg.vision_motion_per_hour:
            return False
        self.motion_times.append(t)
        self.last_motion = t
        return True


class Store:
    """The frames folder: writes JPEGs and label lines, keeps the disk cap."""

    def __init__(self, cfg: config.Config, root: Path | None = None) -> None:
        self.cfg = cfg
        self.root = Path(root or cfg.vision_dir)
        self.frames = self.root / "frames"
        self.labels = self.root / "labels"
        self.frames.mkdir(parents=True, exist_ok=True)
        self.labels.mkdir(parents=True, exist_ok=True)
        self.bytes = self._scan()
        self.saved: Counter[str] = Counter()
        self.evicted = 0

    def save(self, s: Save, label: dict, extra: dict) -> Path:
        from PIL import Image

        f = s.frame
        lt = time.localtime(f.wall)
        day = time.strftime("%Y-%m-%d", lt)
        folder = self.frames / day
        folder.mkdir(exist_ok=True)
        name = f"{time.strftime('%H%M%S', lt)}-{f.seq:08d}-{s.reason}.jpg"
        path = folder / name
        Image.fromarray(f.grey).save(path, quality=self.cfg.vision_jpeg_quality)
        self.bytes += path.stat().st_size
        line = {
            "file": f"{day}/{name}",
            "at": round(f.wall, 3),
            "reason": s.reason,
            "phase": s.phase or None,
            **label,
            **extra,
        }
        with open(self.labels / f"{day}.jsonl", "a", encoding="utf-8") as out:
            out.write(json.dumps(line) + "\n")
        self.saved[s.reason] += 1
        return path

    def evict(self) -> int:
        """Delete the oldest frames, least useful kind first, until under the
        cap and with enough of the card free. Returns how many went."""
        cap = self.cfg.vision_cap_gb * 1e9
        gone = 0
        if self.bytes <= cap and self._free() >= self.cfg.vision_min_free:
            return 0
        files = sorted(self.frames.glob("*/*.jpg"), key=lambda p: (p.parent.name, p.name))
        by_kind: dict[str, list[Path]] = {k: [] for k in KEEP_ORDER}
        for p in files:
            kind = p.stem.rsplit("-", 1)[-1]
            by_kind.setdefault(kind, []).append(p)
        for kind in KEEP_ORDER:
            for p in by_kind.get(kind, []):
                if self.bytes <= cap and self._free() >= self.cfg.vision_min_free:
                    break
                with contextlib.suppress(OSError):
                    size = p.stat().st_size
                    p.unlink()
                    self.bytes -= size
                    gone += 1
        for day in self.frames.iterdir():
            with contextlib.suppress(OSError):
                day.rmdir()  # only if empty
        self.evicted += gone
        if gone:
            log.info("vision: evicted %d old frames (%.2f GB kept)", gone, self.bytes / 1e9)
        return gone

    def _scan(self) -> int:
        return sum(p.stat().st_size for p in self.frames.glob("*/*.jpg"))

    def _free(self) -> float:
        usage = shutil.disk_usage(self.root)
        return usage.free / usage.total


PHOTO_SIZE = (640, 480)
MAX_PHOTO = 80_000  # bytes: base64 and the rest still fit an IoT message
CAT_FRAMES = 20  # saved per night, for training


class NightWatch:
    """Runs the model when watch.Watch says so, writes down what it saw, and
    puts a message in the outbox for each cat. Nothing here may stop the
    collector: every failure is logged and shown in the status."""

    def __init__(self, cfg: config.Config, store: Store, load=Detector) -> None:
        self.cfg = cfg
        self.store = store
        self.outbox = store.root / "outbox"
        self.log_dir = store.root / "detections"
        self.watch = Watch(cfg.vision_cat_min, cfg.vision_sweep_s)
        self.error = ""
        self.ms = 0.0
        self.cat_frames = 0
        self.settings: dict | None = None
        self.was_active = False
        self.started = 0.0  # when the last watch began (unix)
        self.detector = None
        if not cfg.vision_model:
            return
        try:
            self.log_dir.mkdir(exist_ok=True)
            self.detector = load(Path(cfg.vision_model), cfg.vision_floor_roi)
        except Exception as exc:
            self.error = str(exc) or type(exc).__name__
            log.error("vision: no night watch: %s", self.error)
        else:
            log.info("vision: night watch ready with %s", self.detector.name)
        self.refresh()

    def refresh(self) -> None:
        """Pick up a change of settings (and tidy the outbox)."""
        new = sightings.load_settings(Path(self.cfg.vision_settings)) or {
            "cats": True,
            "hours": self.cfg.vision_cat_hours,
        }
        if new != self.settings:
            self.settings = new
            self.watch.hours = Hours.parse(new["hours"]) if new["cats"] else None
            if self.detector is not None:
                log.info("vision: cat watch %s", new["hours"] if new["cats"] else "off")
        sightings.prune(self.outbox, time.time())

    def feed(self, f: Frame) -> bool:
        """One frame. True if it shows a cat worth keeping for training."""
        if self.detector is None:
            return False
        try:
            return self._feed(f)
        except Exception as exc:
            # Off until a restart, rather than failing five times a second.
            self.error = str(exc) or type(exc).__name__
            self.detector = None
            log.exception("vision: the night watch stopped")
            return False

    def _feed(self, f: Frame) -> bool:
        due = self.watch.due(f)
        if self.watch.active != self.was_active:
            self._begin_or_end(f)
        if not due:
            return False
        found = self.detector.run(f.grey)
        self.ms = self.detector.ms
        self._write_down(f, found)
        sighting = self.watch.result(f, found)
        if sighting is not None:
            self._report(sighting)
        cat = any(d.kind == "cat" and d.score >= self.cfg.vision_cat_min for d in found)
        if cat and self.cat_frames < CAT_FRAMES:
            self.cat_frames += 1
            return True
        return False

    def _begin_or_end(self, f: Frame) -> None:
        self.was_active = self.watch.active
        if self.was_active:
            self.started, self.cat_frames = f.wall, 0
            log.info("vision: watching for cats until the end of %s", self.settings["hours"])
        else:
            s = self.watch.summary()
            log.info("vision: watch over: looks %s, cats %d", s["looks"], s["cats"])

    def _write_down(self, f: Frame, found: list[Detection]) -> None:
        """Every detection, one JSON line per look that saw anything."""
        if not found:
            return
        line = {
            "at": round(f.wall, 3),
            "why": self.watch.why,
            "ms": round(self.ms),
            "model": self.detector.name,
            "found": [d.to_dict() for d in found[:10]],
        }
        day = time.strftime("%Y-%m-%d", time.localtime(f.wall))
        try:
            with open(self.log_dir / f"{day}.jsonl", "a", encoding="utf-8") as out:
                out.write(json.dumps(line) + "\n")
        except OSError as exc:
            log.error("vision: couldn't write a detection down: %s", exc)

    def _report(self, s: Sighting) -> None:
        log.info("vision: cat, score %.2f", s.cat.score)
        doc = {
            "id": f"d-{int(s.frame.wall * 1000)}",
            "at": round(s.frame.wall, 3),
            "kind": "cat",
            "score": s.cat.score,
            "model": self.detector.name,
            "jpeg": base64.b64encode(photo(s.frame.grey, s.cat.box)).decode(),
        }
        try:
            sightings.put(self.outbox, doc)
        except OSError as exc:
            log.error("vision: couldn't pass the cat on: %s", exc)

    def status(self) -> dict:
        if not self.cfg.vision_model:
            state = "off"
        elif self.detector is None:
            state = "error"
        elif self.watch.active:
            state = "watching"
        else:
            state = "waiting" if self.watch.hours else "off"
        out = {"state": state, "looks": self.watch.looks.total(), "cats": self.watch.cats}
        if self.started:
            out["since"] = round(self.started)
        if self.ms:
            out["ms"] = round(self.ms)
        if self.detector is not None:
            out["model"] = self.detector.name
        if self.error:
            out["error"] = self.error[:80]
        return out


def photo(grey: np.ndarray, box: tuple) -> bytes:
    """The frame as a JPEG for the notification: brightened, the cat boxed."""
    from PIL import Image, ImageDraw

    from .detect import stretch

    img = Image.fromarray(stretch(grey)).resize(PHOTO_SIZE)
    w, h = PHOTO_SIZE
    x0, y0, x1, y1 = box
    corners = (x0 * w, y0 * h, min(x1 * w, w - 1), min(y1 * h, h - 1))
    ImageDraw.Draw(img).rectangle(corners, outline=255, width=2)
    for quality in (80, 60, 40, 20):
        out = io.BytesIO()
        img.save(out, "JPEG", quality=quality)
        if out.tell() <= MAX_PHOTO:
            break
    return out.getvalue()


def cpu_c() -> float | None:
    try:
        return round(int(Path("/sys/class/thermal/thermal_zone0/temp").read_text()) / 1000, 1)
    except (OSError, ValueError):
        return None


def run(cfg: config.Config, stop=lambda: False) -> None:
    store = Store(cfg)
    policy = Policy(cfg)
    night = NightWatch(cfg, store)
    ring: FrameRing | None = None
    ino = None
    last_seq = 0
    next_reopen = next_evict = next_status = 0.0
    log.info(
        "vision: collecting to %s (cap %.1f GB, %.2f GB there now)",
        store.root,
        cfg.vision_cap_gb,
        store.bytes / 1e9,
    )
    store.evict()
    while not stop():
        now = time.monotonic()
        if now >= next_reopen:
            next_reopen = now + REOPEN_S
            night.refresh()
            try:
                st = os.stat(cfg.frames_path)
                if ring is None or st.st_ino != ino:
                    if ring is not None:
                        ring.close()
                    ring, ino = FrameRing.open(cfg.frames_path), st.st_ino
                    last_seq = max(0, ring.newest_seq() - 1)
                    log.info("vision: reading %s", cfg.frames_path)
            except (OSError, ValueError) as exc:
                if ring is not None:
                    log.warning("vision: lost the frame ring (%s)", exc)
                ring = None
        if ring is not None:
            for f in ring.history(newer_than=last_seq):
                last_seq = f.seq
                saves = policy.feed(f)
                if night.feed(f):
                    saves = [s for s in saves if s.frame.seq != f.seq] + [Save(f, "cat")]
                for s in saves:
                    extra = {"cpu_c": cpu_c(), "version": __version__}
                    try:
                        store.save(s, policy.label(s.frame), extra)
                    except OSError as exc:
                        log.error("vision: couldn't save a frame: %s", exc)
            if ring.newest_seq() < last_seq:  # garaged restarted: a new ring
                last_seq = 0
        if now >= next_evict:
            next_evict = now + EVICT_EVERY_S
            store.evict()
        if now >= next_status:
            next_status = now + STATUS_EVERY_S
            write_status(store, ring is not None, night)
        time.sleep(POLL_S)


def write_status(store: Store, reading: bool, night: NightWatch | None = None) -> None:
    status = {
        "at": round(time.time(), 1),
        "reading": reading,
        "saved_since_start": dict(store.saved),
        "evicted_since_start": store.evicted,
        "gb": round(store.bytes / 1e9, 3),
        "version": __version__,
    }
    if night is not None:
        status["watch"] = night.status()
    with contextlib.suppress(OSError):
        sightings.write_json(store.root / "status.json", status)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="garaged-vision", description="Frame collector")
    parser.add_argument("--config", type=Path, default=config.DEFAULT_CONFIG)
    args = parser.parse_args(argv)
    logging.basicConfig(level=logging.INFO, format="%(levelname)s %(message)s", stream=sys.stderr)
    cfg = config.load(args.config if args.config.exists() else None)
    with contextlib.suppress(KeyboardInterrupt):
        run(cfg)
    return 0


def _minutes(hhmm: str) -> int:
    h, m = hhmm.split(":")
    return int(h) * 60 + int(m)


if __name__ == "__main__":
    sys.exit(main())
