"""Snapshot requests over the IoT link: checks, one at a time, photo then
upload to the presigned URL, and an ack for every outcome. Plus the real
uploader against a local HTTP server."""

from __future__ import annotations

import http.server
import threading
from pathlib import Path

import pytest
from test_cloud import ACKS, SNAPSHOTS, FakeMqtt

from garaged.cloud import CloudLink, Rejected, UploadError, parse_snapshot_request, upload_jpeg
from garaged.fake import PLACEHOLDER_JPEG

URL = (
    "https://garaged-snapshots-1.s3.ca-central-1.amazonaws.com/door-1/s-1.jpg"
    "?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Security-Token=secret&X-Amz-Signature=abc"
)


class Uploader:
    def __init__(self) -> None:
        self.calls: list[tuple[str, bytes]] = []
        self.error: Exception | None = None

    def __call__(self, url: str, path: Path) -> int:
        if self.error:
            raise self.error
        data = path.read_bytes()
        self.calls.append((url, data))
        return len(data)


class Threads:
    """Runs snapshot work when the test says so, instead of on a thread."""

    def __init__(self) -> None:
        self.pending: list = []

    def __call__(self, fn) -> None:
        self.pending.append(fn)

    def run(self) -> None:
        while self.pending:
            self.pending.pop(0)()


class Snap:
    def __init__(self, rig) -> None:
        self.rig = rig
        self.uploader = Uploader()
        self.threads = Threads()
        self.link = CloudLink(
            rig.cfg,
            rig.ctl,
            rig.loop,
            rig.clock,
            client_factory=FakeMqtt,
            uploader=self.uploader,
            run_in_thread=self.threads,
        )
        self.mqtt: FakeMqtt = self.link.client
        self.link.start()
        self.mqtt.connect()
        rig.advance(0)

    def request(self, sid: str = "s-1", age: float = 0.1, **fields) -> None:
        msg = {"id": sid, "issued_at": self.rig.clock.wall() - age, "ttl": 10, "upload_url": URL}
        self.mqtt.deliver(SNAPSHOTS, msg | fields)
        self.rig.advance(0)

    def finish(self) -> None:
        self.threads.run()
        self.rig.advance(0)

    def acks(self) -> list[dict]:
        return self.mqtt.on(ACKS)


@pytest.fixture
def snap(rig):
    return Snap(rig)


def test_snapshot_is_taken_uploaded_and_acked(snap, rig):
    snap.request()
    assert snap.acks() == []  # nothing until the photo is done
    snap.finish()
    assert rig.hw.camera.captures == 1
    assert snap.uploader.calls == [(URL, PLACEHOLDER_JPEG)]
    (ack,) = snap.acks()
    assert ack["id"] == "s-1" and ack["ok"] is True and ack["code"] == "uploaded"
    assert ack["bytes"] == len(PLACEHOLDER_JPEG)
    assert "capture_ms" in ack and "upload_ms" in ack
    assert rig.ctl.status()["cloud"]["last_snapshot"]["code"] == "uploaded"


def test_snapshot_never_touches_the_relay(snap, rig):
    snap.request()
    snap.finish()
    assert rig.relay.pulses == []


def test_one_snapshot_at_a_time(snap):
    snap.request("s-1")
    snap.request("s-2")
    assert [(a["id"], a["code"]) for a in snap.acks()] == [("s-2", "busy")]
    snap.finish()
    snap.request("s-3")
    snap.finish()
    assert [a["code"] for a in snap.acks()] == ["busy", "uploaded", "uploaded"]


def test_upload_failure_is_acked(snap):
    snap.uploader.error = UploadError("S3 said 403 AccessDenied")
    snap.request()
    snap.finish()
    (ack,) = snap.acks()
    assert ack["ok"] is False and ack["code"] == "upload_failed"
    assert "AccessDenied" in ack["message"]


def test_camera_failure_is_acked_and_frees_the_camera(snap, rig):
    def broken(path):
        raise RuntimeError("no camera found")

    rig.hw.camera.capture = broken
    snap.request("s-1")
    snap.finish()
    assert snap.acks()[-1]["code"] == "camera_error"
    assert "no camera found" in snap.acks()[-1]["message"]
    assert snap.uploader.calls == []
    snap.request("s-2")  # not stuck busy
    assert snap.threads.pending


def test_expired_request_takes_no_photo(snap, rig):
    snap.request(age=11)
    snap.finish()
    assert rig.hw.camera.captures == 0
    assert snap.acks()[0]["code"] == "expired"


def test_duplicate_request_takes_one_photo(snap, rig):
    snap.request("s-1")
    snap.finish()
    snap.request("s-1")
    snap.finish()
    assert rig.hw.camera.captures == 1
    assert len(snap.acks()) == 1


@pytest.mark.parametrize(
    "url",
    [
        "http://bucket.s3.ca-central-1.amazonaws.com/x.jpg",  # not https
        "https://evil.example.com/x.jpg",
        "https://amazonaws.com.evil.example/x.jpg",
        "https://bucket.s3.amazonaws.com:8443/x.jpg",  # odd port
        "file:///etc/garaged/certs/device.key",
        "",
        None,
        12,
        "https://bucket.s3.amazonaws.com/" + "a" * 7000,
    ],
)
def test_upload_only_goes_to_aws_over_https(url):
    msg = f'{{"id": "s-1", "issued_at": 100, "upload_url": {_json(url)}}}'.encode()
    with pytest.raises(Rejected) as exc:
        parse_snapshot_request(msg, now=100, max_ttl=10, skew=2)
    assert exc.value.code == "invalid" and exc.value.command_id == "s-1"


def test_signature_is_not_logged(snap, caplog):
    caplog.set_level("INFO")
    snap.request()
    snap.finish()
    assert "secret" not in caplog.text and "Signature" not in caplog.text
    assert "garaged-snapshots-1.s3.ca-central-1.amazonaws.com/door-1/s-1.jpg" in caplog.text


def test_snapshot_payload_may_be_bigger_than_a_command():
    long_url = URL + "&pad=" + "x" * 3000
    msg = f'{{"id": "s-1", "issued_at": 100, "upload_url": "{long_url}"}}'.encode()
    assert len(msg) > 2048
    assert parse_snapshot_request(msg, now=100, max_ttl=10, skew=2).upload_url == long_url


def _json(value) -> str:
    import json

    return json.dumps(value)


# -- the real uploader, against a local server ------------------------------------------


class _Handler(http.server.BaseHTTPRequestHandler):
    status = 200
    body = b""
    got: list = []

    def do_PUT(self):  # noqa: N802
        n = int(self.headers["Content-Length"])
        type(self).got.append((self.path, self.headers["Content-Type"], self.rfile.read(n)))
        self.send_response(self.status)
        self.send_header("Content-Length", str(len(self.body)))
        self.end_headers()
        self.wfile.write(self.body)

    def log_message(self, *args):
        pass


@pytest.fixture
def server():
    _Handler.got = []
    _Handler.status, _Handler.body = 200, b""
    srv = http.server.HTTPServer(("127.0.0.1", 0), _Handler)
    t = threading.Thread(target=srv.serve_forever, daemon=True)
    t.start()
    yield srv
    srv.shutdown()
    srv.server_close()


def test_upload_puts_the_jpeg_with_the_signed_content_type(server, tmp_path):
    photo = tmp_path / "p.jpg"
    photo.write_bytes(PLACEHOLDER_JPEG)
    url = f"http://127.0.0.1:{server.server_port}/door-1/s-1.jpg?X-Amz-Signature=abc"
    assert upload_jpeg(url, photo) == len(PLACEHOLDER_JPEG)
    assert _Handler.got == [("/door-1/s-1.jpg?X-Amz-Signature=abc", "image/jpeg", PLACEHOLDER_JPEG)]


def test_upload_reports_the_s3_error_code(server, tmp_path):
    _Handler.status = 403
    _Handler.body = b"<Error><Code>AccessDenied</Code><Message>Expired</Message></Error>"
    photo = tmp_path / "p.jpg"
    photo.write_bytes(PLACEHOLDER_JPEG)
    with pytest.raises(UploadError, match="403 AccessDenied"):
        upload_jpeg(f"http://127.0.0.1:{server.server_port}/x.jpg", photo, sleep=lambda s: None)
    assert len(_Handler.got) == 1  # a 4xx (e.g. expired URL) is not retried


def test_upload_retries_a_server_error(server, tmp_path):
    _Handler.status = 503
    _Handler.body = b"<Error><Code>SlowDown</Code></Error>"
    photo = tmp_path / "p.jpg"
    photo.write_bytes(PLACEHOLDER_JPEG)
    with pytest.raises(UploadError, match="503 SlowDown"):
        upload_jpeg(f"http://127.0.0.1:{server.server_port}/x.jpg", photo, sleep=lambda s: None)
    assert len(_Handler.got) == 3


def test_upload_reports_an_unreachable_host(tmp_path):
    photo = tmp_path / "p.jpg"
    photo.write_bytes(PLACEHOLDER_JPEG)
    with pytest.raises(UploadError, match="upload failed"):
        upload_jpeg("http://127.0.0.1:9/x.jpg", photo, timeout=0.2, sleep=lambda s: None)


def test_upload_looks_up_ipv4_only(server, tmp_path, monkeypatch):
    # The house router never answers AAAA queries for S3 bucket names, which
    # cost 20 s per upload; the Pi has no IPv6 internet route anyway.
    import socket

    real = socket.getaddrinfo
    families = []

    def spy(host, port, family=0, *args, **kwargs):
        families.append(family)
        return real(host, port, family, *args, **kwargs)

    monkeypatch.setattr(socket, "getaddrinfo", spy)
    photo = tmp_path / "p.jpg"
    photo.write_bytes(PLACEHOLDER_JPEG)
    upload_jpeg(f"http://localhost:{server.server_port}/x.jpg", photo)
    assert families == [socket.AF_INET]
