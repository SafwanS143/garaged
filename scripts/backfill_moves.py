#!/usr/bin/env python3
"""Backfill the door's moves into garaged-history (docs/maintenance.md).

    python scripts/backfill_moves.py --journal journal.txt            # show them
    python scripts/backfill_moves.py --journal journal.txt --write    # store them

From version 0.10.0 the Pi publishes each move itself. This fills in the ones
before that from two records of the same state changes:

  - the cloud's events table (garaged-events), from the evening of Dec 15;
  - optionally the Pi's journal, for the runs before that table existed:
      ssh garage "sudo journalctl -u garaged -o short-unix" > journal.txt

A full run is CLOSED -> OPENING -> OPEN or OPEN -> CLOSING -> CLOSED with
nothing in between. Runs that started part-way or reversed get no travel time,
the same as on the Pi, but an arrival still counts towards the cycles.

Travel is measured from one reed letting go to the other closing. For a run
the wall button or a remote started, that's the gap between the two records.
For our own presses the first record is the end of the relay pulse, so the time
from there to the reed letting go is taken off: the run's own motion_ms from
the journal, or this door's median (MOTION_S) for older runs.

The outdoor temperature is added by the alerts Lambda's next daily check.
Safe to run again: a move within 2 s of a stored one is skipped.

Needs boto3 and an AWS login: aws sso login --profile garaged
"""

from __future__ import annotations

import argparse
import re
import statistics
import sys
from datetime import datetime
from decimal import Decimal
from pathlib import Path

PULSE_S = 0.4
DEBOUNCE_S = 0.05
# Relay closing -> reed letting go: medians of the presses the Pi timed itself,
# Dec 17-21 (5 up, 3 down).
MOTION_S = {"up": 0.4695, "down": 0.1647}
# Both reeds were in place and seeing their magnets from here (session 6).
FIRST = datetime.fromisoformat("2026-12-15T00:45:00-05:00").timestamp()
MAX_TRAVEL_S = 18.5

DOOR_RE = re.compile(r"^(\d+\.\d+) .*? door (\w+) -> (\w+) \((\w+), (.*?)\)(?: in [\d.]+ s)?$")
TIMING_RE = re.compile(r"^(\d+\.\d+) .*? timings .*\bmotion_ms ([\d.]+)")


def from_journal(text: str) -> tuple[list[tuple[float, str, str, str]], list[tuple[float, float]]]:
    """(time, state, reason, source) of each change, and (time, motion seconds)."""
    states, motions = [], []
    for line in text.splitlines():
        if m := DOOR_RE.match(line):
            states.append((float(m[1]), m[3], m[4], m[5]))
        elif m := TIMING_RE.match(line):
            motions.append((float(m[1]), float(m[2]) / 1000))
    return states, motions


def merge(journal: list, events: list) -> list:
    """Both records in one list. The journal line is written within a few ms
    of the change; where both have one, the cloud's own time wins."""
    first = events[0][0] - 2 if events else float("inf")
    return [r for r in journal if FIRST <= r[0] < first] + [r for r in events if r[0] >= FIRST]


def moves(states: list, motions: list) -> list[dict]:
    out = []
    before = "UNKNOWN"
    for prev, cur in zip([(0.0, "UNKNOWN", "", ""), *states], states, strict=False):
        start, moving, started, _ = prev
        at, state, reason, source = cur
        kind = source.split(" (", 1)[0]
        if reason == "travel_timeout":
            up = moving == "OPENING"
            out.append({"at": at, "dir": "up" if up else "down", "result": reason, "source": kind})
        elif reason == "arrived" and state in ("OPEN", "CLOSED") and moving != "FAULT":
            d = "up" if state == "OPEN" else "down"
            move = {"at": at, "dir": d, "result": reason, "source": kind}
            if (before, moving) in (("CLOSED", "OPENING"), ("OPEN", "CLOSING")) and (
                0 < at - start < MAX_TRAVEL_S and (moving == "OPENING") == (d == "up")
            ):
                travel = at - start
                if started == "pressed":
                    own = [s for t, s in motions if 0 <= t - start < 1.5]
                    travel -= (own[0] if own else MOTION_S[d]) - PULSE_S + DEBOUNCE_S
                move["travel_s"] = round(travel, 3)
            out.append(move)
        before = moving
    return out


def report(rows: list[dict]) -> None:
    for m in rows:
        at = datetime.fromtimestamp(m["at"]).strftime("%b %d %H:%M:%S")
        travel = f"{m['travel_s']:7.3f} s" if "travel_s" in m else " " * 9
        print(f"{at}  {m['dir']:<4} {m['result']:<14} {travel}  {m['source']}")
    for d in ("up", "down"):
        t = [m["travel_s"] for m in rows if m["dir"] == d and "travel_s" in m]
        if t:
            print(
                f"{d}: {len(t)} full runs, median {statistics.median(t):.3f} s,"
                f" {min(t):.3f}-{max(t):.3f} s"
            )


def query_all(table, key: str, value: str) -> list[dict]:
    from boto3.dynamodb.conditions import Key

    items, extra = [], {}
    while True:
        page = table.query(KeyConditionExpression=Key(key).eq(value), **extra)
        items += page["Items"]
        if "LastEvaluatedKey" not in page:
            return items
        extra = {"ExclusiveStartKey": page["LastEvaluatedKey"]}


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    ap.add_argument("--journal", type=Path, help="journalctl -o short-unix output from the Pi")
    ap.add_argument("--write", action="store_true", help="store them (default: only show them)")
    ap.add_argument("--door", default="1")
    ap.add_argument("--profile", default="garaged")
    ap.add_argument("--region", default="ca-central-1")
    args = ap.parse_args()
    try:
        import boto3
    except ModuleNotFoundError:
        sys.exit(f"backfill_moves.py needs boto3: {sys.executable} -m pip install boto3")

    db = boto3.Session(profile_name=args.profile, region_name=args.region).resource("dynamodb")
    events = [
        (float(e["since_ms"]) / 1000, e["state"], e["reason"], e["source"])
        for e in query_all(db.Table("garaged-events"), "door", args.door)
    ]
    journal, motions = [], []
    if args.journal:
        journal, motions = from_journal(args.journal.read_text(encoding="utf-8", errors="replace"))
    rows = moves(merge(journal, events), motions)
    report(rows)

    history = db.Table("garaged-history")
    key = f"door-{args.door}#move"
    stored = [int(i["t"]) for i in query_all(history, "k", key)]
    new = [m for m in rows if all(abs(m["at"] * 1000 - t) > 2000 for t in stored)]
    print(f"{len(rows)} moves, {len(new)} not stored yet")
    if not args.write:
        print("nothing written (add --write)")
        return 0
    for m in new:
        item = {"k": key, "t": int(m["at"] * 1000), "backfilled": True}
        item |= {f: m[f] for f in ("dir", "result", "source")}
        if "travel_s" in m:
            item["travel_s"] = Decimal(str(m["travel_s"]))
        history.put_item(Item=item)
    print(f"stored {len(new)}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
