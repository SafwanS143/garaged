"""garagectl: talk to the running garaged.

    garagectl status
    garagectl open | close [--warn 5] | stop | press
    garagectl snapshot
    garagectl sim wall | reverse | set closed|open|middle    (fake hardware only)

Exit code: 0 done (or nothing to do), 1 refused or invalid, 2 daemon unreachable.
"""

from __future__ import annotations

import argparse
import json
import os
import sys
import time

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
    close = sub.add_parser("close", help="close (does nothing if already closed)")
    close.add_argument("--warn", type=int, choices=[0, 5], default=0, help="beep N s first")
    sub.add_parser("stop", help="stop a moving door, or cancel a close warning")
    sub.add_parser("press", help="press the button (for a part-way door)")
    sub.add_parser("snapshot", help="take a photo on the Pi")
    sim = sub.add_parser("sim", help="move the simulated door (fake hardware only)")
    sim.add_argument("action", choices=["wall", "reverse", "set"])
    sim.add_argument("position", nargs="?", choices=["closed", "open", "middle"])
    args = parser.parse_args(argv)

    if args.cmd == "status":
        payload: dict = {"op": "status"}
    elif args.cmd == "snapshot":
        payload = {"op": "snapshot"}
    elif args.cmd == "sim":
        if (args.action == "set") != (args.position is not None):
            parser.error("use 'sim set closed|open|middle', or 'sim wall' / 'sim reverse'")
        payload = {"op": "sim", "action": args.action, "position": args.position}
    else:
        payload = {"op": "command", "intent": args.cmd, "source": args.source}
        if args.cmd == "close":
            payload["warn_s"] = args.warn

    try:
        reply = request(args.socket, payload)
    except (OSError, ValueError) as exc:
        print(f"garagectl: can't reach garaged at {args.socket}: {exc}", file=sys.stderr)
        return 2

    if args.json:
        print(json.dumps(reply, indent=2))
    elif args.cmd == "status" and reply.get("ok"):
        print(format_status(reply))
    elif args.cmd == "snapshot" and reply.get("ok"):
        print(f"saved {reply['path']} ({reply['bytes']} bytes)")
    else:
        state = f" [{reply['state']}]" if "state" in reply else ""
        print(f"{reply.get('code', 'ok')}: {reply.get('message', '')}{state}")
    return 0 if reply.get("ok") else 1


def format_status(s: dict, now: float | None = None) -> str:
    now = time.time() if now is None else now
    since = time.strftime("%H:%M:%S", time.localtime(s["state_since"]))
    lines = [
        f"{s['state']} for {_ago(now - s['state_since'])} "
        f"(since {since}, {s['source']}, {s['reason']})"
    ]
    if s.get("fault"):
        lines.append(f"  fault: {s['fault']}")
    if s.get("warning"):
        lines.append(f"  close warning: closing in {s['warning']['remaining_s']} s")
    cloud = s.get("cloud")
    if cloud:
        line = "connected" if cloud["connected"] else "NOT connected"
        last = cloud.get("last_command")
        if last:
            at = time.strftime("%H:%M:%S", time.localtime(last["at"]))
            line += f" | last command {last['intent']} at {at}: {last['code']}"
        lines.append(f"  cloud: {line}")
    reeds = s["reeds"]
    lines.append(
        f"  reeds: closed={'on' if reeds['closed'] else 'off'} "
        f"open={'on' if reeds['open'] else 'off'} | {s['hardware']} hardware | v{s['version']}"
    )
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
