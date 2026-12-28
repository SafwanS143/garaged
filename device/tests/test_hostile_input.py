"""Nothing garaged reads may stop it. An exception on the loop thread ends the
daemon (loop.py), so a message or a file that gets one past its parser is a way
to keep the door from working: for good if the message is retained, or the file
is read again on the next start.

Three kinds of input, least trusted first: files written by garaged-lan (the
one process that listens on the network) and garaged-vision, both sandboxed so
that taking them over can't touch the door; messages from the cloud; and
garaged's own files after a power cut.

The named cases are the ones that got through on Dec 27, 2026. Hypothesis looks
for more; `HYPOTHESIS_PROFILE=long pytest tests/test_hostile_input.py` looks
harder, with new random cases every time."""

from __future__ import annotations

import json
import os
import time

import pytest
from hypothesis import HealthCheck, given, settings
from hypothesis import strategies as st
from test_cloud import ACKS, COMMANDS, SHADOW, SNAPSHOTS, Cloud
from test_lan import DAY, acl_doc, payload
from test_sightings import DOC

from garaged import cloud as cloud_module
from garaged import sightings
from garaged.clock import FakeClock
from garaged.lan import AclStore, parse_acl, read_identity
from garaged.live import _parse_event

HUGE = "9" * 400  # a whole number too big for a float
DEEP = "[" * 100_000  # nested past Python's recursion limit
DIGITS = "9" * 5000  # past Python's limit for reading a whole number
FINGERPRINT = ":".join(["AB"] * 32)

NOW = 1_800_000_000.0
COMMAND = {"id": "c-1", "intent": "open", "issued_at": NOW, "ttl": 10, "source": "app (Mom)"}
S3 = "https://garaged-snapshots-1.s3.ca-central-1.amazonaws.com"
SNAPSHOT = {"id": "s-1", "issued_at": NOW, "ttl": 10, "upload_url": f"{S3}/door-1/s-1.jpg?X-Amz=1"}
LIVE = {"id": "v-1", "issued_at": NOW, "ttl": 10, "action": "start", "source": "app (Mom)"}

PARSERS = {
    "command": (cloud_module.parse_command, COMMAND),
    "snapshot": (cloud_module.parse_snapshot_request, SNAPSHOT),
    "live": (cloud_module.parse_live_request, LIVE),
}


def with_raw(doc: dict, field: str, raw: str) -> bytes:
    """doc as JSON, with `field` set to raw JSON text json.dumps wouldn't write."""
    return json.dumps(doc | {field: "@@"}).replace('"@@"', raw).encode()


def parse(kind: str, data: bytes):
    fn, _ = PARSERS[kind]
    return fn(data, NOW, 10.0, 5.0)


# -- messages from the cloud ---------------------------------------------------------


@pytest.mark.parametrize("kind", PARSERS)
@pytest.mark.parametrize("field", ["issued_at", "ttl"])
@pytest.mark.parametrize("raw", [HUGE, "-" + HUGE, "1e999", "[1]", "{}", "null", '"1"'])
def test_a_number_that_isnt_one_is_refused(kind, field, raw):
    with pytest.raises(cloud_module.Rejected):
        parse(kind, with_raw(PARSERS[kind][1], field, raw))


def test_a_silly_api_at_is_left_out():
    assert parse("command", with_raw(COMMAND, "api_at", HUGE)).api_at is None


@pytest.mark.parametrize("kind", PARSERS)
@pytest.mark.parametrize("data", [DEEP[:2000], DEEP[:8000], '{"id":' + DIGITS[:4500] + "}"])
def test_json_python_cant_read_is_refused(kind, data):
    with pytest.raises(cloud_module.Rejected):
        parse(kind, data.encode())


@pytest.mark.parametrize(
    "url",
    [
        "https://b.s3.amazonaws.com:abc/x",
        "https://b.s3.amazonaws.com:99999/x",
        "https://b.s3.amazonaws.com:8443/x",
        "https://user:pw@b.s3.amazonaws.com/x",
        "https://b.s3.amazonaws.com/x y",
        "https://b.s3.amazonaws.com/x\r\nHost: evil",
        "https://b.s3.amazonaws.com/é",
        "https://[::1/x",
        "https://amazonaws.com.evil.example/x",
        "https://evilamazonaws.com/x",
        "http://b.s3.amazonaws.com/x",
        "file:///etc/passwd",
    ],
)
def test_photos_only_ever_go_to_aws(url):
    with pytest.raises(cloud_module.Rejected):
        parse("snapshot", json.dumps(SNAPSHOT | {"upload_url": url}).encode())


def test_a_bad_message_is_answered_and_the_next_one_still_works(make_rig):
    """The whole path: the loop survives and the door still opens."""
    link = Cloud(make_rig())
    link.online()
    now = str(link.now())
    for topic, data in (
        (COMMANDS, with_raw(COMMAND, "issued_at", HUGE)),
        (COMMANDS, DEEP[:2000].encode()),
        (SNAPSHOTS, DEEP[:8000].encode()),
        (SNAPSHOTS, with_raw(SNAPSHOT | {"upload_url": f"{S3}:x/"}, "issued_at", now)),
    ):
        link.mqtt.deliver(topic, data)
        link.rig.advance(0)
        assert link.mqtt.on(ACKS)[-1]["code"] == "invalid"
    assert link.rig.relay.pulses == []
    link.send("open", id="c-after")
    assert len(link.rig.relay.pulses) == 1


@pytest.mark.parametrize("since", [HUGE, "-" + HUGE, "1e999", "NaN", '"soon"', "null", "true"])
def test_a_shadow_with_a_silly_since_is_ignored(make_rig, since):
    link = Cloud(make_rig())
    link.mqtt.connect()
    link.rig.advance(0)
    reported = {"state": "CLOSED", "source": "local", "reason": "arrived"}
    body = with_raw(reported, "state_since", since).decode()
    link.mqtt.deliver(f"{SHADOW}/get/accepted", f'{{"state":{{"reported":{body}}}}}'.encode())
    link.rig.advance(0)
    assert link.reported()["state_since"] == link.rig.ctl.machine.boot.at


def test_a_shadow_nested_too_deep_is_ignored(make_rig):
    link = Cloud(make_rig())
    link.mqtt.connect()
    link.rig.advance(0)
    link.mqtt.deliver(f"{SHADOW}/get/accepted", DEEP.encode())
    link.rig.advance(0)
    assert link.reported()["state"] == "CLOSED"


# -- the allow-list (a retained message: it comes back on every connect) ---------------


@pytest.mark.parametrize(
    "data",
    [
        DEEP.encode(),
        with_raw(acl_doc(), "published_at", HUGE),
        with_raw(acl_doc(), "v", DIGITS),
        payload(acl_doc() | {"people": [{"sub": ["x"], "name": "Mom", "status": "active"}]}),
        payload(acl_doc() | {"people": [{"sub": "x", "name": {"a": 1}, "status": "active"}]}),
    ],
    ids=["deep", "huge date", "digits", "sub isn't text", "name isn't text"],
)
def test_a_bad_allow_list_is_refused_and_the_old_one_kept(tmp_path, data):
    store = AclStore(tmp_path, FakeClock(), 7 * DAY)
    assert store.receive(payload(acl_doc(Mom="active")))
    assert not store.receive(data)
    assert store.find("sub-mom", "keyMom") is not None


def test_a_damaged_saved_list_doesnt_stop_the_start(tmp_path):
    (tmp_path / "acl.json").write_bytes(DEEP.encode())
    store = AclStore(tmp_path, FakeClock(), 7 * DAY)
    assert store.doc is None and not store.fresh()
    (tmp_path / "acl.json").write_bytes(payload(acl_doc()))
    for age in (DEEP, f'{{"age_s":{HUGE}}}', '{"age_s":1e999}', '{"age_s":NaN}'):
        (tmp_path / "acl-age.json").write_text(age)
        assert not AclStore(tmp_path, FakeClock(), 7 * DAY).fresh()  # unknown: too old


# -- files written by the sandboxed processes --------------------------------------------


@pytest.mark.parametrize(
    "body",
    [
        DEEP,
        "[]",
        f'{{"fingerprint":"{FINGERPRINT}","port":1e999}}',
        f'{{"fingerprint":"{FINGERPRINT}","port":{HUGE}}}',
        f'{{"fingerprint":"{FINGERPRINT}","port":true}}',
        f'{{"fingerprint":"{FINGERPRINT}","port":"4443"}}',
        f'{{"fingerprint":"{FINGERPRINT}","port":4443,"pad":"{"x" * 10_000}"}}',
    ],
)
def test_garaged_lan_cant_stop_garaged_with_its_identity(tmp_path, body):
    path = tmp_path / "identity.json"
    path.write_text(body)
    assert read_identity(path) is None


@pytest.mark.skipif(not hasattr(os, "mkfifo"), reason="needs named pipes")
def test_an_identity_that_isnt_a_plain_file_is_refused_at_once(tmp_path):
    # Opening a pipe nobody writes to waits for ever: the watchdog would kill
    # garaged over and over. And a link could point at any file garaged reads.
    os.mkfifo(tmp_path / "pipe")
    t0 = time.monotonic()
    assert read_identity(tmp_path / "pipe") is None
    assert time.monotonic() - t0 < 1
    real = tmp_path / "real.json"
    real.write_text(json.dumps({"fingerprint": FINGERPRINT, "port": 4443}))
    assert read_identity(real) == {"fingerprint": FINGERPRINT, "port": 4443}
    (tmp_path / "link.json").symlink_to(real)
    assert read_identity(tmp_path / "link.json") is None


def test_garaged_vision_cant_stop_garaged_with_its_outbox(make_rig, tmp_path):
    link = Cloud(make_rig(vision_dir=str(tmp_path / "v")))
    link.online()
    box = tmp_path / "v" / "outbox"
    box.mkdir(parents=True)
    (box / "d-1798000000001.json").write_text(DEEP)
    (box / "d-1798000000002.json").write_text(f'{{"at":{DIGITS}}}')
    good = DOC | {"id": "d-1798000000003", "at": round(link.now(), 3)}
    sightings.put(box, good)
    link.rig.advance(10)
    assert link.mqtt.on("garage/door-1/detections") == [good]


@pytest.mark.parametrize("raw", [HUGE, "-" + HUGE, DIGITS, "1e999"])
def test_garaged_vision_cant_stop_garaged_with_its_status(tmp_path, raw):
    path = tmp_path / "status.json"
    path.write_bytes(with_raw({"watch": {"state": "on"}}, "at", raw))
    assert sightings.health(path, 100.0) in ({}, {"vision": {"state": "stopped"}})
    watch = with_raw({"state": "on"}, "looks", raw).decode()
    path.write_text(f'{{"at":100.0,"watch":{watch}}}')
    assert sightings.health(path, 100.0) in ({}, {"vision": {"state": "on"}})
    path.write_text(DEEP[:8000])
    assert sightings.health(path, 100.0) == {}


def test_a_garbled_event_from_the_video_helper_is_skipped():
    for line in (DEEP, f'{{"event":{DIGITS}}}', "\xff", "[]", ""):
        assert _parse_event(line.encode("latin-1")) is None


# -- anything at all ---------------------------------------------------------------------

# What json.dumps can write and a careless reader trips over, tried often.
nasty = st.sampled_from(
    [10**400, -(10**400), float("inf"), float("nan"), 1e308, True, None, "", []]
)
scalars = (
    nasty
    | st.booleans()
    | st.integers()
    | st.floats()  # NaN and Infinity too: Python's JSON has them
    | st.text(max_size=80)
)
values = st.recursive(
    scalars,
    lambda inner: (
        st.lists(inner, max_size=4) | st.dictionaries(st.text(max_size=12), inner, max_size=4)
    ),
    max_leaves=12,
)


def mutated(doc: dict) -> st.SearchStrategy[bytes]:
    """A good message with some fields replaced by anything, or removed."""
    changes = st.dictionaries(st.sampled_from([*doc, "extra"]), nasty | values, max_size=2)
    drops = st.sets(st.sampled_from(sorted(doc)), max_size=1)
    return st.builds(
        lambda c, d: json.dumps({k: v for k, v in (doc | c).items() if k not in d}).encode(),
        changes,
        drops,
    )


def hostile(doc: dict) -> st.SearchStrategy[bytes]:
    junk = st.binary(max_size=300) | values.map(lambda v: json.dumps(v).encode())
    return mutated(doc) | mutated(doc) | junk  # twice: most tries get past the first check


quick = settings(suppress_health_check=[HealthCheck.function_scoped_fixture])


@pytest.mark.parametrize("kind", PARSERS)
def test_any_message_is_either_good_or_rejected(kind):
    @quick
    @given(hostile(PARSERS[kind][1]))
    def check(data: bytes) -> None:
        try:
            msg = parse(kind, data)
        except cloud_module.Rejected:
            return
        # Whatever is let through is within the rules.
        assert cloud_module.ID_RE.fullmatch(msg.id)
        assert 0 < msg.ttl <= 10
        assert -5 <= NOW - msg.issued_at <= msg.ttl

    check()


@quick
@given(hostile(acl_doc(Mom="active", Dad="restricted")))
def test_any_allow_list_is_either_good_or_refused(data):
    try:
        doc = parse_acl(data)
    except ValueError:
        return
    for p in doc["people"]:
        assert isinstance(p["sub"], str) and isinstance(p["name"], str)
        assert p["status"] in ("active", "restricted")


@quick
@given(hostile({"fingerprint": FINGERPRINT, "port": 4443}))
def test_any_identity_file_is_read_or_ignored(tmp_path_factory, data):
    path = tmp_path_factory.getbasetemp() / "identity-any.json"
    path.write_bytes(data)
    out = read_identity(path)
    assert out is None or 1 <= out["port"] <= 65535


@quick
@given(
    hostile({"at": 100.0, "watch": {"state": "on", "looks": 1, "since": 5}}),
    hostile({"state": "on", "ms": 340, "looks": 121, "cats": 0, "model": "m"}),
)
def test_any_status_file_is_read_or_ignored(tmp_path_factory, whole, watch):
    path = tmp_path_factory.getbasetemp() / "status-any.json"
    for data in (whole, b'{"at":100.0,"watch":' + watch + b"}"):
        path.write_bytes(data)
        json.dumps(sightings.health(path, 100.0))


@quick
@given(hostile(DOC))
def test_any_sighting_is_either_good_or_refused(data):
    try:
        out = sightings.check(json.loads(data))
    except (ValueError, AttributeError):  # AttributeError: not an object (read_json checks)
        return
    assert set(out) == set(DOC)
