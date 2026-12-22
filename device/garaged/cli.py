"""garagectl: talk to the running garaged.

    garagectl status
    garagectl open | close | stop | press
    garagectl snapshot
    garagectl log [-n 20]      door events since the daemon started, with travel times
    garagectl live start | stop | status   live video (starting it here lasts 60 s
                               unless a viewer connects; see live.py)
    garagectl sim wall | reverse | set closed|open|middle    (fake hardware only)
    garagectl frames record --label NAME [--seconds 20]   save camera frames (framestool.py)
    garagectl roi [--door x0,y0,x1,y1] [--ref ...]        draw the motion check's regions
    garagectl motion [--watch]                            run the motion check now

Exit code: 0 done (or nothing to do), 1 refused or invalid, 2 daemon unreachable.
"""

from __future__ import annotations

import argparse
import json
import os
import statistics
import sys
import time
from pathlib import Path

from . import config
from .config import default_socket
from .server import request


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="garagectl", description="Control the garage door")
    parser.add_argument(
        "--socket",
        default=os.environ.get("GARAGED_SOCKET", default_socket()),
        help="daemon socket (default: %(default)s, or $GARAGED_SOCKET)",
    )
    parser.add_argument("--json", action="store_true", help="print the raw reply")
    parser.add_argument("--source", default="cli", help=argparse.SUPPRESS)
    sub = parser.add_subparsers(dest="cmd", required=True)
    sub.add_parser("status", help="door state")
    sub.add_parser("open", help="open (does nothing if already open)")
    sub.add_parser("close", help="close (does nothing if already closed)")
    sub.add_parser("stop", help="stop an opening door, or send a closing one back up")
    sub.add_parser("press", help="press the button (for a part-way door)")
    sub.add_parser("snapshot", help="take a photo on the Pi")
    log_p = sub.add_parser("log", help="door events since the daemon started, with travel times")
    log_p.add_argument("-n", type=int, default=20, help="how many events (default %(default)s)")
    live_p = sub.add_parser("live", help="start, stop or check live video")
    live_p.add_argument("action", choices=["start", "stop", "status"])
    sim = sub.add_parser("sim", help="move the simulated door (fake hardware only)")
    sim.add_argument("action", choices=["wall", "reverse", "set"])
    sim.add_argument("position", nargs="?", choices=["closed", "open", "middle"])
    frames_p = sub.add_parser("frames", help="save camera frames to a clip (for tuning)")
    frames_p.add_argument("action", choices=["record"])
    frames_p.add_argument("--label", required=True, help="what the clip shows, e.g. door-moving")
    frames_p.add_argument("--seconds", type=float, default=20.0, help="up to 3600")
    frames_p.add_argument("--out", type=Path, default=Path.home() / "clips")
    roi_p = sub.add_parser("roi", help="draw the motion check's regions on the newest frame")
    roi_p.add_argument("--out", type=Path, default=Path.home() / "roi.png")
    motion_p = sub.add_parser("motion", help="run the motion check now (no press)")
    motion_p.add_argument("--watch", action="store_true", help="every 0.5 s until Ctrl-C")
    for p in (roi_p, motion_p):
        p.add_argument("--door", help="try a door region x0,y0,x1,y1 instead of the config's")
        p.add_argument("--ref", help="try a reference region (or 'none')")
    parser.add_argument(
        "--config", type=Path, default=config.DEFAULT_CONFIG, help=argparse.SUPPRESS
    )
    args = parser.parse_args(argv)

    if args.cmd in ("frames", "roi", "motion"):
        return camera_tool(args)

    if args.cmd == "status":
        payload: dict = {"op": "status"}
    elif args.cmd == "snapshot":
        payload = {"op": "snapshot"}
    elif args.cmd == "log":
        payload = {"op": "log"}
    elif args.cmd == "live":
        payload = {"op": "live", "action": args.action}
    elif args.cmd == "sim":
        if (args.action == "set") != (args.position is not None):
            parser.error("use 'sim set closed|open|middle', or 'sim wall' / 'sim reverse'")
        payload = {"op": "sim", "action": args.action, "position": args.position}
    else:
        payload = {"op": "command", "intent": args.cmd, "source": args.source}

    try:
        reply = request(args.socket, payload)
    except (OSError, ValueError) as exc:
        print(f"garagectl: can't reach garaged at {args.socket}: {exc}", file=sys.stderr)
        return 2

    if args.json:
        print(json.dumps(reply, indent=2))
    elif args.cmd == "status" and reply.get("ok"):
        print(format_status(reply))
    elif args.cmd == "log" and reply.get("ok"):
        print(format_log(reply["events"], args.n))
    elif args.cmd == "live" and args.action == "status" and reply.get("ok"):
        print(format_live(reply))
    elif args.cmd == "snapshot" and reply.get("ok"):
        print(f"saved {reply['path']} ({reply['bytes']} bytes)")
    else:
        state = f" [{reply['state']}]" if "state" in reply else ""
        print(f"{reply.get('code', 'ok')}: {reply.get('message', '')}{state}")
    return 0 if reply.get("ok") else 1


def camera_tool(args) -> int:
    from . import framestool

    cfg = config.load(args.config if args.config.exists() else None)
    try:
        if args.cmd == "frames":
            framestool.record(cfg, args.label, args.seconds, args.out)
            return 0
        door = framestool.parse_roi(args.door)
        ref = framestool.parse_roi(args.ref)
        if args.cmd == "roi":
            framestool.draw_roi(cfg, door, ref, args.out)
            return 0
        return framestool.motion(cfg, door, ref, args.watch)
    except KeyboardInterrupt:
        return 0
    except ValueError as exc:
        print(f"garagectl: {exc}", file=sys.stderr)
        return 1


def format_status(s: dict, now: float | None = None) -> str:
    now = time.time() if now is None else now
    since = time.strftime("%H:%M:%S", time.localtime(s["state_since"]))
    lines = [
        f"{s['state']} for {_ago(now - s['state_since'])} "
        f"(since {since}, {s['source']}, {s['reason']})"
    ]
    if s.get("fault"):
        lines.append(f"  fault: {s['fault']}")
    if s.get("close_paused"):
        lines.append("  voice close PAUSED: the door reversed; a wall-button/app press clears it")
    cloud = s.get("cloud")
    if cloud:
        line = "connected" if cloud["connected"] else "NOT connected"
        last = cloud.get("last_command")
        if last:
            at = time.strftime("%H:%M:%S", time.localtime(last["at"]))
            line += f" | last command {last['intent']} at {at}: {last['code']}"
        lines.append(f"  cloud: {line}")
    cam = s.get("camera")
    if cam and cam.get("mode") != "on_demand":
        if cam.get("running"):
            line = f"running, {cam.get('fps')} fps" + (" (live)" if cam.get("live") else "")
        else:
            line = f"NOT running ({cam.get('error') or 'starting'})"
        if cam.get("restarts"):
            line += f", {cam['restarts']} restart(s)"
        lines.append(f"  camera: {line}")
    lan = s.get("lan")
    if lan:
        acl = lan.get("acl", {})
        if not acl.get("present"):
            line = "no allow-list yet"
        else:
            age = acl.get("age_s")
            line = f"{acl.get('keys', 0)} phone(s), {acl.get('people', 0)} people, "
            line += "age unknown" if age is None else f"list {age / 3600:.1f} h old"
            line += "" if acl.get("fresh") else " (TOO OLD: home access refused)"
        if lan.get("queued"):
            line += f" | {lan['queued']} tap(s) to upload"
        if lan.get("fingerprint"):
            line += f" | {lan.get('ip')}:{lan.get('port')}"
        else:
            line += " | garaged-lan not running (no identity.json)"
        lines.append(f"  home access: {line}")
    reeds = s["reeds"]
    lines.append(
        f"  reeds: closed={'on' if reeds['closed'] else 'off'} "
        f"open={'on' if reeds['open'] else 'off'} | {s['hardware']} hardware | v{s['version']}"
    )
    return "\n".join(lines)


def format_live(s: dict) -> str:
    lines = [f"live video: {s['state']}"]
    if s["state"] in ("starting", "on"):
        lines.append(f"  viewers: {s['viewers']}, stops in {s['ends_in']} s unless renewed")
    lines.append(f"  sessions since start: {s['sessions']}, frames sent: {s['frames']}")
    for key, label in (("last_source", "last asked by"), ("last_stop", "last stop")):
        if s.get(key):
            lines.append(f"  {label}: {s[key]}")
    if s.get("last_error"):
        lines.append(f"  last error: {s['last_error']}")
    return "\n".join(lines)


def format_log(events: list[dict], n: int = 20) -> str:
    """The last `n` events, then travel-time stats over all of them."""
    lines = []
    for e in events[-n:] if n > 0 else []:
        at = time.strftime("%m-%d %H:%M:%S", time.localtime(e["at"]))
        travel = f"{e['travel_s']:5.1f} s" if e.get("travel_s") is not None else " " * 7
        move = f"{e['old']} -> {e['new']}"
        lines.append(f"{at}  {move:<20} {e['reason']:<15} {travel}  {e['source']}")
    runs = {"open": [], "close": []}
    for e in events:
        if e.get("travel_s") is not None:
            runs["open" if e["new"] == "OPEN" else "close"].append(e["travel_s"])
    stats = []
    for name, times in runs.items():
        if times:
            runs_word = "run" if len(times) == 1 else "runs"
            stats.append(
                f"{name} {min(times):.1f}-{max(times):.1f} s "
                f"(median {statistics.median(times):.1f}, {len(times)} {runs_word})"
            )
    lines.append("travel: " + (" | ".join(stats) if stats else "no full runs yet"))
    return "\n".join(lines)


def _ago(seconds: float) -> str:
    seconds = max(0, int(seconds))
    if seconds < 60:
        return f"{seconds}s"
    if seconds < 3600:
        return f"{seconds // 60}m {seconds % 60:02d}s"
    return f"{seconds // 3600}h {seconds % 3600 // 60:02d}m"


if __name__ == "__main__":
    sys.exit(main())
