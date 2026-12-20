"""garagectl's camera tools. They read the frame ring directly (as the login
user, in group garaged-frames), so they never touch the door or slow garaged.

    garagectl frames record --label door-moving-up --seconds 20
        save the frames as they arrive, with the door state, to one .npz
        (~/clips by default): the clips the motion check is tuned on
    garagectl roi [--door x0,y0,x1,y1] [--ref x0,y0,x1,y1]
        draw the motion check's regions on the newest frame (a PNG)
    garagectl motion [--watch] [--door ...] [--ref ...]
        run the motion check on the newest frames now, without pressing
"""

from __future__ import annotations

import json
import signal
import time
from pathlib import Path

from .config import Config
from .frames import FrameRing
from .motion import Blur, Checker, Params


def parse_roi(text: str | None) -> tuple[float, ...] | None:
    if text is None:
        return None
    if text.strip() in ("", "none"):
        return ()
    parts = tuple(float(v) for v in text.split(","))
    if len(parts) != 4:
        raise ValueError("a region is x0,y0,x1,y1 (fractions of the frame)")
    return parts


def params(cfg: Config, door: tuple | None = None, ref: tuple | None = None) -> Params:
    return Params(
        door_roi=door if door is not None else cfg.motion_door_roi,
        ref_roi=ref if ref is not None else cfg.motion_ref_roi,
        blur_ratio=cfg.motion_blur_ratio,
        travel_min=cfg.motion_travel_min,
        travel_lag_px=cfg.motion_travel_lag_px,
    )


def open_ring(cfg: Config) -> FrameRing:
    try:
        return FrameRing.open(cfg.frames_path)
    except FileNotFoundError:
        raise SystemExit(
            f"no frame ring at {cfg.frames_path}: is garaged running with camera_always_on?"
        ) from None
    except PermissionError:
        raise SystemExit(
            f"can't read {cfg.frames_path}: add yourself to group {cfg.frames_group} "
            "(then log in again)"
        ) from None


# -- record -------------------------------------------------------------------------------


def record(cfg: Config, label: str, seconds: float, out_dir: Path) -> Path:
    """Save every frame as it arrives, as a grey JPEG, with one line of
    metadata each in meta.jsonl: <out_dir>/<stamp>-<label>/. Long recordings
    are fine (one JPEG is ~50-90 KB, 5 a second): record a whole session of
    door moves, then cut it into clips on the laptop (scripts/motion_clips.py)."""
    from PIL import Image

    if not label.replace("-", "").replace("_", "").isalnum():
        raise SystemExit("label: letters, digits, - and _ only")
    seconds = max(1.0, min(seconds, 3600.0))
    ring = open_ring(cfg)
    clip = out_dir / f"{time.strftime('%Y%m%d-%H%M%S')}-{label}"
    clip.mkdir(parents=True, exist_ok=False)
    n = missed = 0
    first = last_at = None
    states: set[str] = set()
    # Start with the last ~2 s already in the ring, so a clip catches the
    # moment just before you pressed Enter.
    now = time.monotonic()
    backlog = [f for f in ring.history() if f.mono >= now - 2.0]
    last = backlog[-1].seq if backlog else ring.newest_seq()
    end = now + seconds
    print(f"recording '{label}' to {clip} for {seconds:g} s (Ctrl-C stops)...", flush=True)

    def stop(*_) -> None:
        raise KeyboardInterrupt

    signal.signal(signal.SIGTERM, stop)  # `kill` stops it cleanly too
    with open(clip / "meta.jsonl", "w", encoding="utf-8") as meta:

        def save(f) -> None:
            nonlocal n, first, last_at
            name = f"{f.seq:08d}.jpg"
            Image.fromarray(f.grey).save(clip / name, quality=92)
            meta.write(json.dumps({"file": name, **f.meta()}) + "\n")
            meta.flush()
            n += 1
            first = first if first is not None else f.wall
            last_at = f.wall
            states.add(f.door.state)

        try:
            for f in backlog:
                save(f)
            while time.monotonic() < end:
                time.sleep(0.03)
                newest = ring.newest_seq()
                for seq in range(last + 1, newest + 1):
                    f = ring.read(seq)
                    if f is None:
                        missed += 1
                        continue
                    save(f)
                last = max(last, newest)
        except KeyboardInterrupt:
            pass
    if n == 0:
        raise SystemExit("no frames arrived: is the camera running? (garagectl status)")
    span = (last_at or 0) - (first or 0)
    print(
        f"saved {n} frames over {span:.1f} s ({n / max(span, 0.001):.1f} fps) to {clip}, "
        f"door {', '.join(sorted(states))}" + (f", {missed} missed" if missed else "")
    )
    return clip


# -- regions ------------------------------------------------------------------------------


def draw_roi(cfg: Config, door: tuple | None, ref: tuple | None, out: Path) -> Path:
    from PIL import Image, ImageDraw

    ring = open_ring(cfg)
    frame = ring.newest()
    if frame is None:
        raise SystemExit("no frame in the ring yet")
    p = params(cfg, door, ref)
    img = Image.fromarray(frame.grey).convert("RGB")
    d = ImageDraw.Draw(img)
    w, h = img.size
    regions = ((p.door_roi, (0, 220, 180), "door"), (p.ref_roi, (255, 140, 0), "ref"))
    for roi, colour, name in regions:
        if not roi:
            continue
        box = (roi[0] * w, roi[1] * h, roi[2] * w, roi[3] * h)
        d.rectangle(box, outline=colour, width=3)
        d.text((box[0] + 6, box[1] + 4), name, fill=colour)
    # A 10% grid makes picking fractions easy.
    for i in range(1, 10):
        d.line([(w * i / 10, 0), (w * i / 10, 8)], fill=(255, 255, 255))
        d.line([(0, h * i / 10), (8, h * i / 10)], fill=(255, 255, 255))
        d.text((w * i / 10 + 2, 10), f".{i}", fill=(255, 255, 255))
        d.text((10, h * i / 10 + 2), f".{i}", fill=(255, 255, 255))
    out.parent.mkdir(parents=True, exist_ok=True)
    img.save(out)
    taken = time.strftime("%H:%M:%S", time.localtime(frame.wall))
    print(f"saved {out} ({w}x{h}, frame from {taken}, door {frame.door.state})")
    return out


# -- motion -------------------------------------------------------------------------------


def motion(cfg: Config, door: tuple | None, ref: tuple | None, watch: bool) -> int:
    ring = open_ring(cfg)
    p = params(cfg, door, ref)
    # This process keeps its own blur history from the frames it reads: the
    # ring holds ~5 s at 5 fps, enough for a first baseline; --watch builds
    # the full 2-minute one as it goes.
    blur = Blur(p.ref_roi) if p.ref_roi else None
    checker = Checker(ring, p, cfg.motion_gap_s, time.monotonic, blur)
    seen = 0
    while True:
        if blur is not None:
            for f in ring.history(newer_than=seen):
                blur.observe(f.grey, f.mono)
                seen = f.seq
        r = checker.check()
        newest = ring.newest()
        state = newest.door.state if newest else "?"
        scores = ", ".join(
            f"{k} {v:.2f}"
            for k, v in (("blur", r.blur), ("travel", r.travel), ("lag", r.lag_px))
            if v is not None
        )
        gap = f", gap {r.gap_s:.2f} s" if r.gap_s else ""
        why = f" ({r.reason})" if r.reason else ""
        print(
            f"{time.strftime('%H:%M:%S')} {r.result:<11}{why} {scores}{gap}, "
            f"{r.ms:.1f} ms [door {state}]",
            flush=True,
        )
        if not watch:
            return 0 if r.result != "unavailable" else 1
        time.sleep(0.5)
