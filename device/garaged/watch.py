"""The night watch: when to look for a cat, and when to say so (docs/vision.md).

Pure logic, fed every frame of the ring (5 a second) by vision.py. The camera
sees about a third of the garage floor, so a cat is often in view for only a
few seconds: one look every few minutes would mostly miss it. Instead, inside
the watch hours:

- Something moved (a cheap comparison on every frame, no model): look at once,
  twice a second, until SETTLE_S after the last movement.
- Nothing moves: look once every vision_sweep_s (a minute), for a cat that
  walked in slowly or is lying still.

A cat in 2 of 3 looks in a row starts an episode, and the caller sends one
message. While it goes on, a look every EPISODE_LOOK_S keeps track of the
cat; EPISODE_END_S without one ends it. Who hears of it, and the cooldown
between notifications, are the cloud's (api/internal/api/cats.go).

The watch hours are everyone's together: each person picks their own. When
one person's begin while a cat is already there, that's a new episode, or
they'd never hear of a cat that arrived in somebody else's hours.

Someone watching live video needs the CPU more, and sees the cat anyway:
looks are at most one every LIVE_LOOK_S then. While the door moves there are
none.
"""

from __future__ import annotations

import time
from collections import Counter, deque
from collections.abc import Callable
from dataclasses import dataclass

import numpy as np

from .detect import Detection
from .frames import Frame
from .hours import Hours

LOOK_S = 0.5  # between looks after a movement: every 2nd or 3rd frame
SETTLE_S = 5.0
EPISODE_LOOK_S = 5.0
EPISODE_END_S = 120.0
LIVE_LOOK_S = 10.0
CONFIRM, OF = 2, 3  # a cat in 2 of 3 looks
STREAK_GAP_S = 11.0  # looks further apart than this don't count together (live: 10 s)
# During an episode a fainter cat still counts, so one half hidden behind the
# snowblower doesn't end the episode and start another.
KEEP_RATIO = 0.6

# Movement: BLOCK x BLOCK pixel averages against the frame ~1 s earlier. A
# cat's length at the far end of the floor is ~100 px, 6 blocks.
BLOCK = 16
MOVED_LEVEL = 4.0  # grey levels a block must change by
MOVED_BLOCKS = 4
MOVING = ("OPENING", "CLOSING")


def blocks(grey: np.ndarray) -> np.ndarray:
    """The frame as BLOCK x BLOCK averages (sensor noise mostly averages out)."""
    h, w = grey.shape[0] // BLOCK, grey.shape[1] // BLOCK
    g = grey[: h * BLOCK, : w * BLOCK].reshape(h, BLOCK, w, BLOCK)
    return g.mean(axis=(1, 3), dtype=np.float32)


def moved(now: np.ndarray, before: np.ndarray) -> int:
    """How many blocks changed, a change of the whole picture's brightness
    (the camera adjusting its exposure) taken out."""
    diff = now - before
    return int(np.count_nonzero(np.abs(diff - np.median(diff)) > MOVED_LEVEL))


class Motion:
    """Has anything in the picture moved in the last second?"""

    def __init__(self) -> None:
        self.past: deque[tuple[float, np.ndarray]] = deque()

    def feed(self, f: Frame) -> bool:
        now = blocks(f.grey)
        self.past.append((f.mono, now))
        while len(self.past) > 1 and f.mono - self.past[1][0] >= 1.0:
            self.past.popleft()
        at, before = self.past[0]
        if not 0.8 <= f.mono - at <= 2.0 or before.shape != now.shape:
            return False
        return moved(now, before) >= MOVED_BLOCKS


@dataclass(frozen=True)
class Sighting:
    """An episode's start: what to tell the owner."""

    frame: Frame
    cat: Detection


class Watch:
    def __init__(
        self,
        cat_min: float,
        sweep_s: float,
        local_time: Callable[[float], time.struct_time] = time.localtime,
    ) -> None:
        self.cat_min = cat_min
        self.sweep_s = sweep_s
        self.local_time = local_time
        self.hours: tuple[Hours, ...] = ()  # none: off
        self.open: frozenset[Hours] = frozenset()  # those it is now
        self.active = False
        self.motion = Motion()
        self.reset()

    def reset(self) -> None:
        self.last_look = self.last_moved = self.last_cat = float("-inf")
        self.recent: deque[tuple[float, Frame, Detection | None]] = deque(maxlen=OF)
        self.episode = False
        self.why = ""  # of the last look: motion | sweep | episode
        self.looks: Counter[str] = Counter()
        self.cats = 0

    def due(self, f: Frame) -> bool:
        """Should the model look at this frame? Call with every frame, in
        order; if True, give the answer to result()."""
        lt = self.local_time(f.wall)
        was, self.open = self.open, frozenset(h for h in self.hours if h.contain(lt))
        on = bool(self.open)
        if self.episode and self.open - was:
            self.episode = False
            self.recent.clear()
        if on != self.active:
            self.active = on
            if on:
                self.motion = Motion()
                self.reset()
        if not on:
            return False
        if f.door.state in MOVING:
            self.motion = Motion()  # the door itself isn't a reason to look
            return False
        t = f.mono
        if self.motion.feed(f):
            self.last_moved = t
        if self.episode and t - self.last_cat > EPISODE_END_S:
            self.episode = False
            self.recent.clear()
        since = t - self.last_look
        # A look that saw a cat is followed up at once, moving or not.
        maybe = not self.episode and bool(self.recent) and self.recent[-1][2] is not None
        if maybe or (not self.episode and t - self.last_moved <= SETTLE_S):
            why, every = "motion", LOOK_S
        elif self.episode:
            why, every = "episode", EPISODE_LOOK_S
        else:
            why, every = "sweep", self.sweep_s
        if f.door.live:
            every = max(every, LIVE_LOOK_S)
        if since < every - 0.05:  # frames aren't exactly 0.2 s apart
            return False
        self.why, self.last_look = why, t
        self.looks[why] += 1
        return True

    def result(self, f: Frame, found: list[Detection]) -> Sighting | None:
        """What the model saw in the frame due() asked about. A Sighting once
        per episode."""
        cat = max((d for d in found if d.kind == "cat"), key=lambda d: d.score, default=None)
        if self.episode:
            if cat is not None and cat.score >= self.cat_min * KEEP_RATIO:
                self.last_cat = f.mono
            return None
        if cat is not None and cat.score < self.cat_min:
            cat = None
        while self.recent and f.mono - self.recent[0][0] > STREAK_GAP_S * (OF - 1):
            self.recent.popleft()
        self.recent.append((f.mono, f, cat))
        hits = [(d, frame) for _, frame, d in self.recent if d is not None]
        if len(hits) < CONFIRM:
            return None
        self.episode, self.last_cat = True, f.mono
        self.cats += 1
        best, frame = max(hits, key=lambda h: h[0].score)
        return Sighting(frame, best)

    def summary(self) -> dict:
        return {"looks": dict(self.looks), "cats": self.cats}
