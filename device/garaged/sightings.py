"""What garaged-vision tells garaged about the night watch, and back.

garaged-vision has no network and no door socket, so everything goes through
two folders, each written by one side and only read by the other:

    /var/lib/garaged/vision/settings.json     garaged writes: the hours to watch,
                                              from the app (docs/iot.md, config)
    /var/lib/garaged-vision/outbox/<id>.json  garaged-vision writes: one per
                                              cat, ready for MQTT, photo inside
    /var/lib/garaged-vision/status.json       garaged-vision writes: is it on,
                                              what has it looked at

garaged checks each message as it would one from a stranger: whatever happens
to garaged-vision, all it can do is send a made-up photo to the garage's own
activity log. Files stay in the outbox for a day, so an internet outage only
delays them. garaged remembers which it sent only until it restarts, then
sends them again: the cloud knows a message by its id and ignores a second.
"""

from __future__ import annotations

import base64
import binascii
import json
import logging
import math
import os
import re
import stat
import time
from pathlib import Path

from .hours import Hours

log = logging.getLogger("garaged")

ID_RE = re.compile(r"d-\d{13}")
# IoT Core takes 128 KB. The photo is about a third smaller than its base64.
MAX_MESSAGE = 120_000
KEEP_S = 24 * 3600.0  # garaged-vision deletes older files
STATUS_FRESH_S = 300.0


def write_json(path: Path, doc: dict) -> None:
    """All of it or nothing: the reader never sees half a file."""
    tmp = path.with_name(path.name + ".tmp")
    tmp.write_text(json.dumps(doc, separators=(",", ":")), encoding="utf-8")
    os.replace(tmp, path)


def read_json(path: Path, limit: int) -> dict:
    """A JSON object from a regular file of at most `limit` bytes. No
    symlinks: garaged reads files another user wrote."""
    fd = os.open(path, os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0))
    with os.fdopen(fd, "rb") as f:
        st = os.fstat(f.fileno())
        if not stat.S_ISREG(st.st_mode) or st.st_size > limit:
            raise ValueError("not a regular file, or too big")
        doc = json.loads(f.read(limit + 1))
    if not isinstance(doc, dict):
        raise ValueError("not a JSON object")
    return doc


# -- settings: cloud -> garaged -> garaged-vision --------------------------------------


def parse_settings(section: object) -> dict | None:
    """The config message's `vision` part, or None if it isn't usable (an
    older cloud doesn't send one). `hours` has everyone's, none = off."""
    if not isinstance(section, dict) or not isinstance(section.get("hours"), list):
        return None
    try:
        for hours in section["hours"]:
            Hours.parse(hours)
    except ValueError as exc:
        log.warning("vision: ignored the watch settings from the cloud: %s", exc)
        return None
    return {"hours": section["hours"]}


def describe(settings: dict) -> str:
    return " and ".join(settings["hours"]) or "off"


def save_settings(path: Path, section: object) -> bool:
    """Write them down for garaged-vision if they changed. Never raises."""
    new = parse_settings(section)
    if new is None or new == load_settings(path):
        return False
    try:
        write_json(path, new)
    except OSError as exc:
        log.error("vision: couldn't save the watch settings: %s", exc)
        return False
    log.info("vision: cat watch %s", describe(new))
    return True


def load_settings(path: Path) -> dict | None:
    try:
        return parse_settings(read_json(path, 4096))
    except (OSError, ValueError):
        return None


# -- sightings: garaged-vision -> garaged -> cloud -------------------------------------


def put(outbox: Path, doc: dict) -> Path:
    outbox.mkdir(exist_ok=True)
    path = outbox / f"{doc['id']}.json"
    write_json(path, doc)
    return path


def prune(outbox: Path, now: float) -> None:
    for path in outbox.glob("d-*"):
        try:
            if now - path.stat().st_mtime > KEEP_S:
                path.unlink()
        except OSError:
            continue


def check(doc: dict) -> dict:
    """The message to publish, with only the fields the cloud expects.
    Raises ValueError if anything about it is off."""
    out: dict = {"id": doc.get("id"), "kind": doc.get("kind"), "model": doc.get("model")}
    if not isinstance(out["id"], str) or not ID_RE.fullmatch(out["id"]):
        raise ValueError("bad id")
    if out["kind"] != "cat":
        raise ValueError("bad kind")
    if not isinstance(out["model"], str) or not re.fullmatch(r"[\w.-]{1,40}", out["model"]):
        raise ValueError("bad model")
    for name, low, high in (("at", 1.7e9, 4e9), ("score", 0, 1)):
        v = doc.get(name)
        if isinstance(v, bool) or not isinstance(v, int | float) or not low <= v <= high:
            raise ValueError(f"bad {name}")
        out[name] = v
    try:
        photo = base64.b64decode(doc.get("jpeg", ""), validate=True)
    except (TypeError, binascii.Error):
        raise ValueError("bad photo") from None
    if not photo.startswith(b"\xff\xd8\xff"):
        raise ValueError("the photo isn't a JPEG")
    out["jpeg"] = doc["jpeg"]
    return out


class Outbox:
    """garaged's side: what's new in the outbox. Loop thread."""

    def __init__(self, folder: Path, now=time.time) -> None:
        self.folder = folder
        self.now = now
        self.seen: set[str] = set()

    def fresh(self) -> list[dict]:
        """Messages not given out yet, oldest first. A bad file is logged
        once and skipped."""
        try:
            names = sorted(e.name for e in os.scandir(self.folder) if e.name.endswith(".json"))
        except OSError:
            return []  # garaged-vision isn't installed, or never saw a cat
        out = []
        for name in names:
            if name in self.seen:
                continue
            self.seen.add(name)
            try:
                doc = check(read_json(self.folder / name, MAX_MESSAGE))
                if f"{doc['id']}.json" != name:
                    raise ValueError("the id isn't the file name")
            except (OSError, ValueError) as exc:
                log.warning("vision: ignored outbox file %.40r: %s", name, exc)
                continue
            if -60 <= self.now() - doc["at"] <= KEEP_S:
                out.append(doc)
        self.seen.intersection_update(names)
        return out


def health(status: Path, now: float) -> dict:
    """The night watch's part of the shadow's health, from status.json."""
    try:
        doc = read_json(status, 8192)
        watch = doc["watch"]
        if math.fabs(now - doc["at"]) > STATUS_FRESH_S:
            return {"vision": {"state": "stopped"}}
        out = {"state": str(watch["state"])[:12]}
        for key in ("model", "error"):
            if isinstance(watch.get(key), str):
                out[key] = watch[key][:80]
        for key in ("ms", "looks", "cats", "since"):
            v = watch.get(key)
            if isinstance(v, int | float) and not isinstance(v, bool) and math.isfinite(v):
                out[key] = v
        return {"vision": out}
    except (OSError, ValueError, KeyError, TypeError):
        return {}
