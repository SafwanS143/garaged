"""garaged's LAN socket on simulated hardware, for garaged-lan's own tests
(device/lan/internal/garaged/client_test.go), which starts this:

    python lan_socket.py /tmp/x/lan.sock      (Unix only)

One person, Mom, with one phone. Prints "ready", then serves until stdin closes.
"""

from __future__ import annotations

import json
import sys
import threading
from pathlib import Path

from garaged import fake
from garaged.clock import RealClock
from garaged.config import Config
from garaged.controller import Controller
from garaged.lan import AclStore, AuditQueue, LanControl, LanServer
from garaged.loop import EventLoop


def main(address: str) -> None:
    directory = Path(address).parent
    clock = RealClock()
    loop = EventLoop(clock)
    cfg = Config(hardware="fake", snapshot_dir=str(directory / "snaps"))
    hw = fake.build(loop, clock, travel_s=cfg.sim_travel_s, start="closed")
    ctl = Controller(cfg, hw, loop, clock)
    ctl.start()
    acl = AclStore(directory, clock, 7 * 86400)
    mom = {"sub": "sub-mom", "name": "Mom", "status": "active"}
    mom["keys"] = [{"id": "a2V5", "spki": "c3BraQ", "label": "iPhone"}]
    doc = {"v": 1, "door": "1", "rp_id": "app.example", "origin": "https://app.example"}
    doc |= {"published_at": clock.wall(), "people": [mom]}
    assert acl.receive(json.dumps(doc).encode())
    server = LanServer(
        address, LanControl(ctl, acl, AuditQueue(directory / "audit.jsonl", clock, 100), clock)
    )
    server.start()
    threading.Thread(target=loop.run_forever, daemon=True).start()
    print("ready", flush=True)
    sys.stdin.read()
    server.close()


if __name__ == "__main__":
    main(sys.argv[1])
