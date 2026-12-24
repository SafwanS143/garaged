"""The daemon on simulated hardware, driven line by line from another program.

The API's end-to-end test (api/internal/api/e2e_test.go) starts this and plays
the cloud: it delivers what the Lambda publishes and gets back what the Pi
publishes. Everything between the MQTT client and the relay is garaged's own
code. The clock only moves when told to, so a 13 s door takes no time.

One JSON object per line in, one per line out ({"now": .., "published": ..}).
"""

from __future__ import annotations

import base64
import json
import logging
import sys
import tempfile
from pathlib import Path
from types import SimpleNamespace

sys.path.insert(0, str(Path(__file__).parent))

from conftest import Rig  # noqa: E402
from test_cloud import FakeMqtt  # noqa: E402

from garaged import sightings  # noqa: E402
from garaged.cloud import DETECTIONS_POLL_S, CloudLink  # noqa: E402
from garaged.lan import AclStore, AuditQueue, LanControl  # noqa: E402
from garaged.motion import Result  # noqa: E402


class Mqtt(FakeMqtt):
    """Acknowledges a publish at once, as IoT Core does for QoS 1."""

    def publish(self, topic: str, payload: str, qos: int = 0):
        super().publish(topic, payload, qos)
        self._mid += 1
        mid = self._mid
        self.link.loop.post(lambda: self.on_publish(self, None, mid))
        return SimpleNamespace(mid=mid)


class Pi:
    def __init__(self, directory: Path, start: str) -> None:
        self.outbox = directory / "vision" / "outbox"
        self.outbox.parent.mkdir()
        self.rig = Rig(
            directory,
            start,
            vision_dir=str(self.outbox.parent),
            vision_settings=str(directory / "watch.json"),
        )
        loop, clock = self.rig.loop, self.rig.clock
        acl = AclStore(directory / "lan", clock, 7 * 86400)
        queue = AuditQueue(directory / "lan" / "audit.jsonl", clock, 100)
        self.lan = LanControl(self.rig.ctl, acl, queue, clock)
        self.link = CloudLink(
            self.rig.cfg,
            self.rig.ctl,
            loop,
            clock,
            client_factory=Mqtt,
            uploader=lambda _url, path: path.stat().st_size,
            run_in_thread=lambda fn: fn(),
            router_check=lambda: True,
            lan=(acl, queue, dict),
        )
        self.link.client.link = self.link
        self.lan.cloud_connected = lambda: self.link.connected
        self.lan.on_audit = self.link.flush_audit
        self.link.start()

    def do(self, r: dict) -> dict:
        mqtt, out = self.link.client, {}
        match r["op"]:
            case "connect":
                mqtt.connect()
            case "drop":
                mqtt.drop()
            case "deliver":
                mqtt.deliver(r["topic"], base64.b64decode(r["payload"]))
            case "advance":
                self.rig.advance(r["s"])
            case "wall_button":  # someone in the garage, not us
                self.rig.door.press()
            case "camera":  # what the camera check says before a press
                result = Result(r["says"], ms=12.5)
                self.rig.ctl.motion = SimpleNamespace(check=lambda: result)
            case "cat":  # what garaged-vision's night watch leaves in its outbox
                at = self.rig.clock.wall()
                doc = {"id": f"d-{int(at * 1000)}", "at": at, "kind": "cat", "score": 0.8}
                photo = base64.b64encode(b"\xff\xd8\xff\xe0 a cat").decode()
                sightings.put(self.outbox, doc | {"model": "test-640", "jpeg": photo})
                self.rig.advance(DETECTIONS_POLL_S)
            case "watch":  # what garaged told garaged-vision
                out["reply"] = sightings.load_settings(Path(self.rig.cfg.vision_settings)) or {}
            case "lan":  # a tap over home Wi-Fi, as garaged-lan passes it on
                out["reply"] = self.lan._command(r["request"])
        self.rig.advance(0)
        published, mqtt.published = mqtt.published, []
        subscribed, mqtt.subscribed = [t for t, _ in mqtt.subscribed], []
        return out | {
            "now": self.rig.clock.wall(),
            "presses": len(self.rig.relay.pulses),
            "published": published,
            "subscribed": subscribed,
        }


def main() -> None:
    logging.disable(logging.CRITICAL)
    with tempfile.TemporaryDirectory() as directory:
        pi = Pi(Path(directory), sys.argv[1] if len(sys.argv) > 1 else "closed")
        for line in sys.stdin:
            print(json.dumps(pi.do(json.loads(line))), flush=True)


if __name__ == "__main__":
    main()
