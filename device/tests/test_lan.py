"""Home access (lan.py): the allow-list and its age, the audit queue, the LAN
socket's rules, and the cloud link's config and audit topics."""

from __future__ import annotations

import json
from types import SimpleNamespace

import pytest
from test_cloud import FakeMqtt, Reason

from garaged.cloud import CloudLink
from garaged.lan import AclStore, AuditQueue, LanControl, parse_acl, read_identity
from garaged.machine import DoorState

S = DoorState
DAY = 86400.0
CONFIG = "garage/door-1/config"
AUDIT = "garage/door-1/audit"
SHADOW = "$aws/things/garage-door-1/shadow"
RP = "d2kcrt1ymeqae1.cloudfront.net"


def acl_doc(**people_status) -> dict:
    people = [
        {
            "sub": f"sub-{name.lower()}",
            "name": name,
            "role": "family",
            "status": status,
            "keys": [{"id": f"key{name}", "spki": "c3BraQ", "label": "iPhone"}],
        }
        for name, status in (people_status or {"Mom": "active"}).items()
    ]
    return {
        "v": 1,
        "door": "1",
        "rp_id": RP,
        "origin": f"https://{RP}",
        "published_at": 1.0,
        "people": people,
    }


def payload(doc: dict) -> bytes:
    return json.dumps(doc).encode()


class Home:
    """A rig with home access: allow-list, queue, LAN socket logic."""

    def __init__(self, rig, tmp_path, boot: str = "boot-1") -> None:
        self.rig = rig
        self.dir = tmp_path / "lan"
        self.acl = AclStore(self.dir, rig.clock, 7 * DAY)
        self.queue = AuditQueue(self.dir / "audit.jsonl", rig.clock, cap=5, boot=lambda: boot)
        self.control = LanControl(rig.ctl, self.acl, self.queue, rig.clock)

    def cmd(
        self,
        intent: str,
        cid: str = "h-0123456789",
        sub: str = "sub-mom",
        key: str = "keyMom",
        **extra,
    ):
        out = self.control._command(
            {"op": "command", "id": cid, "intent": intent, "person": sub, "key": key, **extra}
        )
        self.rig.advance(0)
        return out


@pytest.fixture
def home(rig, tmp_path):
    h = Home(rig, tmp_path)
    assert h.acl.receive(payload(acl_doc(Mom="active", Dad="restricted")))
    return h


# -- the allow-list ---------------------------------------------------------------


def test_bad_lists_are_refused_and_nothing_is_saved(rig, tmp_path):
    store = AclStore(tmp_path / "lan", rig.clock, 7 * DAY)
    for bad in (
        b"{",
        payload({**acl_doc(), "v": 2}),
        payload({**acl_doc(), "origin": "https://evil.example"}),
        payload({k: v for k, v in acl_doc().items() if k != "published_at"}),
        payload({**acl_doc(), "published_at": "yesterday"}),
        payload({**acl_doc(), "people": [{"sub": "s"}]}),
        payload(
            {**acl_doc(), "people": [{"sub": "s", "name": "n", "status": "removed", "keys": []}]}
        ),
        payload(
            {
                **acl_doc(),
                "people": [
                    {
                        "sub": "s",
                        "name": "n",
                        "status": "active",
                        "keys": [{"id": "a b", "spki": "x"}],
                    }
                ],
            }
        ),
        b"x" * 300_000,
    ):
        assert not store.receive(bad)
    assert not (tmp_path / "lan" / "acl.json").exists()
    assert not store.fresh()


def test_an_older_list_never_replaces_a_newer_one(home, rig):
    # Two removals close together: the cloud's lists can arrive out of order.
    newer = {**acl_doc(Mom="active"), "published_at": 20.0}
    newer["people"][0]["keys"] = []  # her lost phone, removed
    older = {**acl_doc(Mom="active"), "published_at": 10.0}  # still has it
    assert home.acl.receive(payload(newer))
    assert not home.acl.receive(payload(older))
    assert home.acl.find("sub-mom", "keyMom") is None
    assert home.acl.doc["published_at"] == 20.0
    # The same list again (every reconnect sends the retained one) still counts.
    rig.clock.set(rig.clock.monotonic() + 3600)
    assert home.acl.receive(payload(newer))
    assert home.acl.age_s() == 0


def test_list_goes_stale_after_7_days_of_uptime(home, rig):
    assert home.acl.fresh()
    rig.clock.set(rig.clock.monotonic() + 7 * DAY - 60)
    assert home.acl.fresh()
    rig.clock.set(rig.clock.monotonic() + 120)
    assert not home.acl.fresh()
    assert home.acl.summary()["fresh"] is False


def test_wall_clock_jumps_dont_change_the_age(home, rig):
    rig.clock.jump_wall(-30 * DAY)  # a power cut, the clock back at its last save
    assert home.acl.fresh()
    assert home.acl.age_s() == pytest.approx(0, abs=1)


def test_restart_resumes_the_saved_age(home, rig, tmp_path):
    rig.clock.set(rig.clock.monotonic() + 3 * DAY)
    home.acl.save_age()
    # garaged restarts (or the Pi reboots): the age carries on from 3 days.
    again = AclStore(tmp_path / "lan", rig.clock, 7 * DAY)
    assert again.age_s() == pytest.approx(3 * DAY, abs=1)
    rig.clock.set(rig.clock.monotonic() + 4 * DAY + 60)
    assert not again.fresh()


def test_unknown_age_counts_as_stale(home, tmp_path, rig):
    (tmp_path / "lan" / "acl-age.json").unlink()
    again = AclStore(tmp_path / "lan", rig.clock, 7 * DAY)
    assert again.doc is not None and not again.fresh()


def test_saved_file_is_what_garaged_lan_reads(home, tmp_path):
    saved = json.loads((tmp_path / "lan" / "acl.json").read_text())
    assert saved["rp_id"] == RP and [p["name"] for p in saved["people"]] == ["Mom", "Dad"]
    assert parse_acl((tmp_path / "lan" / "acl.json").read_bytes())


# -- the LAN socket ---------------------------------------------------------------


def test_lan_tap_opens_as_the_person_at_home(home, rig):
    out = home.cmd("open")
    assert out["ok"] and out["code"] == "pressed" and out["state"] == "OPENING"
    assert "relay_ms" in out
    assert rig.ctl.machine.source == "app (Mom, at home)"
    entry = home.queue.entries[-1]
    assert entry["id"] == "h-0123456789" and entry["actor"] == "Mom" and entry["via"] == "lan"
    assert entry["code"] == "pressed" and entry["person"] == "sub-mom"


def test_lan_refusals_never_reach_the_door(home, rig):
    cases = [
        ({"cid": "c-not-a-lan-id"}, "error"),
        ({"cid": "h-short"}, "error"),
        ({"sub": "sub-stranger"}, "forbidden"),
        ({"key": "keyDad"}, "forbidden"),  # Mom's sub with Dad's key
        ({"sub": "sub-dad", "key": "keyDad"}, "forbidden"),  # restricted
    ]
    for i, (args, code) in enumerate(cases):
        args.setdefault("cid", f"h-refused-{i:04d}")
        out = home.cmd("open", **args)
        assert out == {**out, "ok": False, "code": code}, args
    out = home.control._command(
        {
            "op": "command",
            "id": "h-0123456789",
            "intent": "dance",
            "person": "sub-mom",
            "key": "keyMom",
        }
    )
    assert out["code"] == "error"
    assert rig.door.presses == 0
    assert home.queue.entries == []


def test_duplicate_command_id_is_refused(home, rig):
    assert home.cmd("open")["code"] == "pressed"
    rig.advance(TRAVEL + 1)
    assert home.cmd("close")["code"] == "error"  # same id
    assert rig.door.presses == 1


def test_stale_list_refuses_every_tap(home, rig):
    rig.clock.set(rig.clock.monotonic() + 8 * DAY)
    assert home.cmd("open")["code"] == "stale"
    assert rig.door.presses == 0


def test_status_only_says_what_the_app_needs(home):
    s = home.control._status()
    assert s["ok"] and s["state"] == "CLOSED" and s["acl"]["fresh"] and s["acl"]["people"] == 2
    assert "health" not in s and "camera" not in s


def test_other_ops_are_refused(home):
    for op in ("snapshot", "sim", "live", "log", None):
        assert home.control.handle({"op": op})["code"] == "error"


def test_lan_tap_counts_as_the_app_for_the_reversal_pause(make_rig, tmp_path):
    rig = make_rig(start="open")
    home = Home(rig, tmp_path)
    home.acl.receive(payload(acl_doc(Mom="active")))
    rig.ctl.close_paused = True  # the door went back up by itself while closing
    out = home.cmd("close", cid="h-closeafterrev")
    assert out["code"] == "pressed"  # the app may close (the person can see the door)
    assert not rig.ctl.close_paused


TRAVEL = 13.2


# -- the audit queue --------------------------------------------------------------


def test_queue_survives_a_restart_and_drops_the_oldest_past_its_cap(home, rig, tmp_path):
    for i in range(7):
        home.queue.add(
            {
                "id": f"h-entry{i:05d}",
                "at": rig.clock.wall(),
                "received_at": rig.clock.wall(),
                "done_at": rig.clock.wall(),
            }
        )
    assert [e["id"] for e in home.queue.entries] == [f"h-entry{i:05d}" for i in range(2, 7)]
    again = AuditQueue(tmp_path / "lan" / "audit.jsonl", rig.clock, cap=5, boot=lambda: "boot-1")
    assert [e["id"] for e in again.entries] == [e["id"] for e in home.queue.entries]
    again.done("h-entry00003")
    third = AuditQueue(tmp_path / "lan" / "audit.jsonl", rig.clock, cap=5, boot=lambda: "boot-1")
    assert "h-entry00003" not in [e["id"] for e in third.entries]


def test_times_are_corrected_when_the_clock_was_wrong(home, rig, tmp_path):
    rig.clock.jump_wall(-5 * 3600)  # power cut: the clock is 5 hours behind
    out = home.cmd("open", cid="h-wrongclock1")
    assert out["ok"]
    wrong = home.queue.entries[-1]["at"]
    rig.clock.jump_wall(5 * 3600)  # NTP sets it
    msg = home.queue.message(home.queue.entries[-1])
    assert msg["api_at"] == pytest.approx(wrong + 5 * 3600, abs=0.01)
    assert msg["approx"] is False
    # From an earlier boot, the times can't be corrected: marked approximate.
    other = AuditQueue(tmp_path / "lan" / "audit.jsonl", rig.clock, boot=lambda: "boot-2")
    assert other.message(other.entries[-1])["approx"] is True


# -- the cloud link: config in, audit out, lan in the shadow ------------------------


class AckingMqtt(FakeMqtt):
    """FakeMqtt whose publish returns a message id, like paho, and can PUBACK."""

    def publish(self, topic: str, payload: str, qos: int = 0):
        super().publish(topic, payload, qos)
        self._mid += 1
        if topic == AUDIT:
            self.audit_mid = self._mid
        return SimpleNamespace(mid=self._mid)

    def puback(self, mid: int) -> None:
        self.on_publish(self, None, mid, Reason(), None)


@pytest.fixture
def linked(home, rig, tmp_path):
    ident = tmp_path / "identity.json"
    ident.write_text(json.dumps({"fingerprint": ":".join(["AB"] * 32), "port": 4443}))

    def section():
        from garaged.lan import shadow_section

        return shadow_section(ident, home.acl, home.queue)

    link = CloudLink(
        rig.cfg,
        rig.ctl,
        rig.loop,
        rig.clock,
        client_factory=AckingMqtt,
        lan=(home.acl, home.queue, section),
    )
    home.control.cloud_connected = lambda: link.connected
    home.control.on_audit = link.flush_audit
    link.start()
    return link


def online(link, rig):
    link.client.connect()
    rig.advance(0)
    link.client.deliver(f"{SHADOW}/get/rejected", {"code": 404})
    rig.advance(0)


def test_subscribes_to_config_only_with_home_access(linked, rig):
    linked.client.connect()
    assert (CONFIG, 1) in linked.client.subscribed


def test_config_topic_updates_the_list(linked, home, rig):
    online(linked, rig)
    linked.client.deliver(CONFIG, acl_doc(Mom="restricted"))
    rig.advance(0)
    assert home.acl.find("sub-mom", "keyMom")["status"] == "restricted"
    assert home.cmd("open", cid="h-restricted1")["code"] == "forbidden"
    lan = linked.client.on(f"{SHADOW}/update")[-1]["state"]["reported"]["lan"]
    assert (
        lan["port"] == 4443 and lan["fingerprint"].startswith("AB:") and lan["acl"]["people"] == 1
    )


def test_offline_taps_upload_once_connected_and_leave_after_puback(linked, home, rig):
    assert home.cmd("open", cid="h-offline0001")["ok"]  # cloud down
    assert linked.client.on(AUDIT) == []
    online(linked, rig)
    sent = linked.client.on(AUDIT)
    assert [m["id"] for m in sent] == ["h-offline0001"]
    assert (
        sent[0]["via"] == "lan"
        and sent[0]["actor"] == "Mom"
        and "api_at" in sent[0]
        and "boot" not in sent[0]
    )
    # Dropped before the PUBACK: it goes again on the next connect.
    linked.client.drop()
    rig.advance(0)
    online(linked, rig)
    assert [m["id"] for m in linked.client.on(AUDIT)] == ["h-offline0001", "h-offline0001"]
    linked.client.puback(linked.client.audit_mid)
    rig.advance(0)
    assert home.queue.entries == []


def test_tap_while_online_uploads_at_once(linked, home, rig):
    online(linked, rig)
    assert home.cmd("open", cid="h-online00001")["ok"]
    assert [m["id"] for m in linked.client.on(AUDIT)] == ["h-online00001"]
    assert home.control._status()["cloud"] is True


def test_read_identity_refuses_junk(tmp_path):
    p = tmp_path / "id.json"
    for junk in (
        "{",
        '{"fingerprint":"zz","port":1}',
        json.dumps({"fingerprint": ":".join(["AB"] * 32), "port": 0}),
    ):
        p.write_text(junk)
        assert read_identity(p) is None
    assert read_identity(tmp_path / "missing.json") is None


def test_garagectl_status_shows_home_access(home, rig, tmp_path):
    from garaged.cli import format_status
    from garaged.lan import shadow_section

    ident = tmp_path / "identity.json"
    ident.write_text(json.dumps({"fingerprint": ":".join(["AB"] * 32), "port": 4443}))
    rig.ctl.status_extras["lan"] = lambda: shadow_section(ident, home.acl, home.queue)
    text = format_status(rig.ctl.status())
    assert "home access: 2 phone(s), 2 people, list 0.0 h old" in text and ":4443" in text
    ident.unlink()
    assert "garaged-lan not running" in format_status(rig.ctl.status())


def test_the_night_watchs_settings_arrive_with_the_list(home, make_rig, tmp_path):
    path = tmp_path / "watch.json"
    rig = make_rig(vision_settings=str(path))
    link = CloudLink(
        rig.cfg,
        rig.ctl,
        rig.loop,
        rig.clock,
        client_factory=AckingMqtt,
        lan=(home.acl, home.queue, dict),
    )
    link.start()
    online(link, rig)
    link.client.deliver(CONFIG, acl_doc())  # an older cloud: nothing about it
    rig.advance(0)
    assert not path.exists()
    link.client.deliver(CONFIG, acl_doc() | {"vision": {"cats": True, "hours": "23:00-05:00"}})
    rig.advance(0)
    assert json.loads(path.read_text()) == {"cats": True, "hours": "23:00-05:00"}
