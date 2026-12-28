"""The AWS IoT Core link: commands in, door state out.

The Pi connects out to IoT Core over MQTT with TLS (port 8883), using its own
X.509 certificate. Nothing connects in to the Pi.

Commands arrive on `<prefix>/commands`:

    {"id": "c-123", "intent": "close", "issued_at": 1765300000.1, "ttl": 10,
     "source": "app"}

`issued_at` is unix time in seconds. A command is dropped, not run, if it is
older than its ttl (capped at command_max_ttl_s), if issued_at is more than
clock_skew_s in the future, or if its id was already seen (MQTT QoS 1 can
deliver a message twice, and a second "stop" would press the button again).
Each command that was run or dropped for being late gets a reply on
`<prefix>/acks` with the controller's result, so the cloud can tell the user.
A command that pressed the relay also gets one message on `<prefix>/timings`
with the time each hop took (API in, Lambda publish, Pi receive, relay, reed
letting go): IoT rules turn it into CloudWatch metrics. `api_at`, when the
command has it, is when API Gateway received the request.

Each move goes on `<prefix>/moves` when the door reaches an end, or stops
answering part-way (`travel_timeout`): direction, travel time and the Pi's
temperature, for the maintenance trend (docs/maintenance.md).

Door state goes to the thing's classic shadow, as `reported` only. The Pi
never subscribes to shadow/update/delta and never acts on `desired`: a stale
desired state would move the door when the Pi reconnects. It clears `desired`
whenever it connects so nothing is left sitting there.

After a restart the Pi asks for the shadow once. If the door is still at the
same end the shadow says, it keeps the old `state_since`, so a restart doesn't
reset the open-too-long timer.

Snapshot requests arrive on `<prefix>/snapshots`:

    {"id": "s-123", "issued_at": 1765300000.1, "ttl": 10,
     "upload_url": "https://<bucket>.s3.ca-central-1.amazonaws.com/door-1/s-123.jpg?X-Amz-..."}

The API Lambda presigns that S3 PUT, so the Pi needs no AWS credentials of
its own. The Pi takes the photo, PUTs it, and acks on `<prefix>/acks` with
code `uploaded`, `busy`, `camera_error` or `upload_failed`. One at a time.

Live video requests arrive on `<prefix>/live` (only subscribed when live
video is configured):

    {"id": "l-123", "issued_at": 1765300000.1, "ttl": 10,
     "action": "start", "source": "app (Mom)"}

`start` is a tap in the app (acked with code `starting` or `streaming`, or
`failed` with the reason); `renew` keeps a running stream going and is not
acked. See live.py.

Cats seen by garaged-vision's night watch go on `<prefix>/detections`, each
with its photo (sightings.py, docs/vision.md). The watch's hours arrive with
the allow-list, on `<prefix>/config`.

Home access (only when lan_socket is configured; lan.py): the allow-list
arrives, retained, on `<prefix>/config` (the Pi may subscribe there, not
publish), and each LAN command goes up on `<prefix>/audit` once connected,
kept on disk until IoT Core has acknowledged it.

Threads: paho's network thread only hands messages over to the event loop;
all checks, commands and shadow reports run on the loop thread, like
everything else that touches the door. A snapshot (camera + upload, a few
seconds) runs on its own thread so it never delays a stop command, and posts
its ack back to the loop.
"""

from __future__ import annotations

import http.client
import json
import logging
import re
import socket
import ssl
import threading
import time
from collections.abc import Callable
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Any
from urllib.parse import urlsplit

from . import __version__, sightings
from .clock import Clock
from .config import Config
from .controller import INTENTS, Controller, app_source
from .health import Health
from .loop import EventLoop, Handle
from .machine import MOVING, DoorState, Transition
from .untrusted import loads, number
from .wan import PING_S, WanLog, router_ok

if TYPE_CHECKING:
    from .lan import AclStore, AuditQueue
    from .live import LiveStream

log = logging.getLogger("garaged")

MAX_PAYLOAD = 2048
MAX_SNAPSHOT_PAYLOAD = 8192  # a presigned URL with a session token is ~1.5 KB
MAX_URL = 6144
MAX_UPLOAD = 10 * 1024 * 1024
# Short attempts, retried: on the garage Wi-Fi (~2% packet loss) a connection
# now and then stalls for many seconds while a fresh one goes straight
# through. 3 x 6 s plus backoff stays well inside the URL's 60 s.
UPLOAD_TIMEOUT_S = 6.0
UPLOAD_ATTEMPTS = 3
ID_RE = re.compile(r"[A-Za-z0-9_.:-]{1,64}")
SOURCE_RE = re.compile(r"[A-Za-z0-9 _.:()'-]{1,64}")
URL_RE = re.compile(r"[!-~]+")  # printable ASCII, no spaces
HOST_RE = re.compile(r"[A-Za-z0-9.-]+\.amazonaws\.com")
GET_TIMEOUT_S = 5.0
DETECTIONS_POLL_S = 3.0  # how often to look in garaged-vision's outbox


@dataclass(frozen=True)
class Command:
    id: str
    intent: str
    issued_at: float
    ttl: float
    source: str
    api_at: float | None = None  # when API Gateway got the request (unix s)
    # The app's "Press anyway" after a `moving` ack: skip the motion check.
    # The controller only honours it from an app source.
    confirm_motion: bool = False


class Rejected(Exception):
    def __init__(self, code: str, message: str, command_id: str | None = None) -> None:
        super().__init__(message)
        self.code = code
        self.message = message
        self.command_id = command_id


@dataclass(frozen=True)
class SnapshotRequest:
    id: str
    issued_at: float
    ttl: float
    upload_url: str

    def where(self) -> str:
        """The upload URL without its query string, which holds the signature
        and a session token: fine to log."""
        parts = urlsplit(self.upload_url)
        return f"{parts.hostname}{parts.path}"


def parse_command(payload: bytes, now: float, max_ttl: float, skew: float) -> Command:
    """Check a command message. Raises Rejected with code invalid, expired or
    future. Doesn't check intent-vs-door-state; the controller does that."""
    msg, cid, issued_at, ttl = _envelope(payload, MAX_PAYLOAD, now, max_ttl, skew, _check_command)
    api_at = number(msg.get("api_at"))
    if api_at is not None and not 0 <= issued_at - api_at < 60:
        api_at = None  # not a sensible time: leave it out of the metrics
    confirm = msg.get("confirm_motion") is True
    return Command(cid, msg["intent"], issued_at, ttl, msg["source"], api_at, confirm)


@dataclass(frozen=True)
class LiveRequest:
    id: str
    issued_at: float
    ttl: float
    action: str  # "start" (a tap) or "renew" (still watching)
    source: str


LIVE_ACTIONS = ("start", "renew")


def parse_live_request(payload: bytes, now: float, max_ttl: float, skew: float) -> LiveRequest:
    """Check a live-video request: the same id / issued_at / ttl rules as a
    command, plus an action and a source."""
    msg, cid, issued_at, ttl = _envelope(payload, MAX_PAYLOAD, now, max_ttl, skew, _check_live)
    return LiveRequest(cid, issued_at, ttl, msg["action"], msg["source"])


def _check_live(msg: dict, cid: str) -> None:
    if msg.get("action") not in LIVE_ACTIONS:
        raise Rejected("invalid", f"action must be one of {', '.join(LIVE_ACTIONS)}", cid)
    msg.setdefault("source", "app")
    source = msg["source"]
    if not isinstance(source, str) or not SOURCE_RE.fullmatch(source):
        raise Rejected("invalid", "source must be a short name", cid)


def _check_command(msg: dict, cid: str) -> None:
    if msg.get("intent") not in INTENTS:
        raise Rejected("invalid", f"intent must be one of {', '.join(INTENTS)}", cid)
    msg.setdefault("source", "app")
    source = msg["source"]
    if not isinstance(source, str) or not SOURCE_RE.fullmatch(source):
        raise Rejected("invalid", "source must be a short name", cid)


def _check_snapshot(msg: dict, cid: str) -> None:
    if not _upload_url_ok(msg.get("upload_url")):
        raise Rejected("invalid", "upload_url must be an https URL on amazonaws.com", cid)


def parse_snapshot_request(
    payload: bytes, now: float, max_ttl: float, skew: float
) -> SnapshotRequest:
    """Check a snapshot request: the same id / issued_at / ttl rules as a
    command, plus an `upload_url` that must be an HTTPS URL on AWS (an S3
    presigned PUT made by the API Lambda)."""
    msg, cid, issued_at, ttl = _envelope(
        payload, MAX_SNAPSHOT_PAYLOAD, now, max_ttl, skew, _check_snapshot
    )
    return SnapshotRequest(cid, issued_at, ttl, msg["upload_url"])


def _envelope(
    payload: bytes,
    limit: int,
    now: float,
    max_ttl: float,
    skew: float,
    check: Callable[[dict, str], None],
) -> tuple[dict, str, float, float]:
    """The checks every message shares: size, JSON, id, then `check` for the
    message's own fields, then issued_at / ttl against the clock."""
    if len(payload) > limit:
        raise Rejected("invalid", f"payload too big ({len(payload)} bytes)")
    try:
        msg = loads(payload)
    except ValueError as exc:
        raise Rejected("invalid", f"not JSON: {exc}") from None
    if not isinstance(msg, dict):
        raise Rejected("invalid", "not a JSON object")

    cid = msg.get("id")
    if not isinstance(cid, str) or not ID_RE.fullmatch(cid):
        raise Rejected("invalid", "id must be 1-64 characters of A-Z a-z 0-9 _ . : -")
    check(msg, cid)
    issued_at = number(msg.get("issued_at"))
    if issued_at is None:
        raise Rejected("invalid", "issued_at must be unix time in seconds", cid)
    ttl = number(msg.get("ttl", max_ttl))
    if ttl is None or ttl <= 0:
        raise Rejected("invalid", "ttl must be a positive number of seconds", cid)
    ttl = min(ttl, max_ttl)

    age = now - issued_at
    what = "command" if check is _check_command else "request"
    if age > ttl:
        raise Rejected("expired", f"{what} is {age:.1f} s old (ttl {ttl:g} s)", cid)
    if age < -skew:
        hint = " (milliseconds? use seconds)" if issued_at > 1e11 else ""
        raise Rejected(
            "future", f"issued_at is {-age:.1f} s in the future; check the clocks{hint}", cid
        )
    return msg, cid, issued_at, ttl


def _upload_url_ok(url: Any) -> bool:
    # Only ever upload to AWS: a bad message must not send garage photos
    # anywhere else.
    # A presigned URL is plain ASCII without spaces, and never names a port or
    # a user. Checked on the raw text: urlsplit quietly drops line breaks.
    if not isinstance(url, str) or len(url) > MAX_URL or not URL_RE.fullmatch(url):
        return False
    try:
        parts = urlsplit(url)
    except ValueError:
        return False
    return parts.scheme == "https" and HOST_RE.fullmatch(parts.netloc) is not None


def upload_jpeg(
    url: str,
    path: Path,
    timeout: float = UPLOAD_TIMEOUT_S,
    attempts: int = UPLOAD_ATTEMPTS,
    sleep: Callable[[float], None] = time.sleep,
) -> int:
    """PUT the photo to a presigned S3 URL. Returns the bytes sent. The
    content type is part of the signature, so it must be exactly image/jpeg.
    Network errors and S3 5xx are retried (a PUT to the same key is
    idempotent); a 4xx, such as an expired URL, is not."""
    data = path.read_bytes()
    if len(data) > MAX_UPLOAD:
        raise UploadError(f"photo too big to upload ({len(data)} bytes)")
    for attempt in range(1, attempts + 1):
        try:
            _put(url, data, timeout)
            return len(data)
        except UploadError as exc:
            if not exc.retryable or attempt == attempts:
                raise
            log.info("cloud: upload attempt %d failed (%s); retrying", attempt, exc)
            sleep(0.5 * attempt)
    raise AssertionError("unreachable")


def _put(url: str, data: bytes, timeout: float) -> None:
    parts = urlsplit(url)
    target = parts.path + (f"?{parts.query}" if parts.query else "")
    conn_cls = _IPv4HTTPSConnection if parts.scheme == "https" else _IPv4HTTPConnection
    conn = conn_cls(parts.hostname, parts.port, timeout=timeout)
    try:
        conn.request("PUT", target, body=data, headers={"Content-Type": "image/jpeg"})
        resp = conn.getresponse()
        body = resp.read(600)
    except OSError as exc:  # DNS, timeouts, connection resets, TLS
        raise UploadError(f"upload failed: {exc}", retryable=True) from None
    finally:
        conn.close()
    if resp.status >= 300:
        # S3 explains itself in XML: <Code>AccessDenied</Code><Message>Request has expired...
        code = re.search(r"<Code>([^<]+)</Code>", body.decode("utf-8", "replace"))
        raise UploadError(
            f"S3 said {resp.status} {code.group(1) if code else resp.reason}",
            retryable=resp.status >= 500,
        )


def _connect_ipv4(host: str, port: int, timeout: float) -> socket.socket:
    """Look up and connect over IPv4 only. The Pi has no IPv6 route to the
    internet, and asking for AAAA records can cost 20 s: the house router
    never answers AAAA queries for S3 bucket names (a CNAME chain), and the
    resolver waits 5 s x 2 tries x 2 nameservers before giving up."""
    last: OSError | None = None
    for *_, addr in socket.getaddrinfo(host, port, socket.AF_INET, socket.SOCK_STREAM):
        sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        sock.settimeout(timeout)
        try:
            sock.connect(addr)
            return sock
        except OSError as exc:
            sock.close()
            last = exc
    raise last or OSError(f"no IPv4 address for {host}")


class _IPv4HTTPConnection(http.client.HTTPConnection):
    """Plain HTTP, only for tests against a local server."""

    def connect(self) -> None:
        self.sock = _connect_ipv4(self.host, self.port, self.timeout)


class _IPv4HTTPSConnection(http.client.HTTPSConnection):
    def __init__(self, host: str, port: int | None, timeout: float) -> None:
        super().__init__(host, port, timeout=timeout, context=ssl.create_default_context())

    def connect(self) -> None:
        sock = _connect_ipv4(self.host, self.port, self.timeout)
        self.sock = self._context.wrap_socket(sock, server_hostname=self.host)


class UploadError(Exception):
    def __init__(self, message: str, retryable: bool = False) -> None:
        super().__init__(message)
        self.retryable = retryable


def _start_thread(fn: Callable[[], None]) -> None:
    threading.Thread(target=fn, name="garaged-snapshot", daemon=True).start()


def make_paho_client(cfg: Config):
    """The real MQTT client. Imported here so the daemon runs (with the cloud
    link off) on a machine without paho-mqtt."""

    import paho.mqtt.client as mqtt

    client = mqtt.Client(
        mqtt.CallbackAPIVersion.VERSION2,
        client_id=cfg.thing_name,
        clean_session=True,
        protocol=mqtt.MQTTv311,
    )
    client.tls_set(
        ca_certs=cfg.iot_ca_file,
        certfile=cfg.iot_cert_file,
        keyfile=cfg.iot_key_file,
        tls_version=ssl.PROTOCOL_TLS_CLIENT,
    )
    client.reconnect_delay_set(min_delay=1, max_delay=60)
    # Log an exception in a callback instead of killing paho's network thread.
    client.suppress_exceptions = True
    client.enable_logger(logging.getLogger("garaged.mqtt"))
    return client


class CloudLink:
    def __init__(
        self,
        cfg: Config,
        controller: Controller,
        loop: EventLoop,
        clock: Clock,
        client_factory: Callable[[Config], Any] = make_paho_client,
        uploader: Callable[[str, Path], int] = upload_jpeg,
        run_in_thread: Callable[[Callable[[], None]], None] = _start_thread,
        live: LiveStream | None = None,
        health: Health | None = None,
        router_check: Callable[[], bool] = router_ok,
        wan_file: Path | None = None,
        lan: tuple[AclStore, AuditQueue, Callable[[], dict]] | None = None,
    ) -> None:
        self.cfg = cfg
        self.controller = controller
        self.live = live
        self.health = health or Health(clock)
        self.loop = loop
        self.clock = clock
        self.client = client_factory(cfg)
        # Next to the snapshots, in garaged's state directory on the Pi.
        if wan_file is None and cfg.snapshot_dir:
            wan_file = Path(cfg.snapshot_dir).parent / "wan.json"
        self.wan = WanLog(clock, wan_file, wifi_drops=self.health.drops_total)
        self._router_check = router_check
        self._wan_timer: Handle | None = None
        self._upload = uploader
        self._run_in_thread = run_in_thread
        prefix = cfg.topic_prefix.rstrip("/")
        shadow = f"$aws/things/{cfg.thing_name}/shadow"
        self.t_commands = f"{prefix}/commands"
        self.t_snapshots = f"{prefix}/snapshots"
        self.t_live = f"{prefix}/live"
        self.t_acks = f"{prefix}/acks"
        self.t_timings = f"{prefix}/timings"
        self.t_wan = f"{prefix}/wan"
        self.t_moves = f"{prefix}/moves"
        self.t_config = f"{prefix}/config"
        self.t_audit = f"{prefix}/audit"
        self.t_detections = f"{prefix}/detections"
        self.outbox = sightings.Outbox(Path(cfg.vision_dir) / "outbox", clock.wall)
        self._vision_status = Path(cfg.vision_dir) / "status.json"
        # Home access: the allow-list, the queue, and the shadow's lan section.
        self.lan = lan
        self._audit_mids: dict[int, str] = {}  # network thread: mid -> command id
        self._audit_lock = threading.Lock()
        self._audit_sent: set[str] = set()  # loop thread: published, waiting for PUBACK
        self.t_update = f"{shadow}/update"
        self.t_update_rejected = f"{shadow}/update/rejected"
        self.t_get = f"{shadow}/get"
        self.t_get_accepted = f"{shadow}/get/accepted"
        self.t_get_rejected = f"{shadow}/get/rejected"

        # Loop-thread state.
        self.connected = False
        self._booted = False  # the post-restart shadow check is done
        self._get_timeout: Handle | None = None
        self._seen: dict[str, float] = {}  # command id -> monotonic time to forget it
        self._last_command: dict | None = None
        self._last_snapshot: dict | None = None
        self._snapshot_busy = False
        self._timing: dict | None = None  # a press waiting for its reed to let go
        self._timing_timeout: Handle | None = None
        self._connects = 0
        self._sub_mid: int | None = None  # network thread only
        self._failing = False  # network thread only: a connect failure was logged

        self.client.on_connect = self._on_connect
        self.client.on_connect_fail = self._on_connect_fail
        self.client.on_disconnect = self._on_disconnect
        self.client.on_subscribe = self._on_subscribe
        self.client.on_message = self._on_message
        self.client.on_publish = self._on_publish
        controller.listeners.append(self._on_transition)
        controller.clock_listeners.append(self._on_clock_jump)
        controller.motion_listeners.append(self._on_motion)
        controller.status_extras["cloud"] = self.status

    # -- lifecycle (main thread) ---------------------------------------------------

    def start(self) -> None:
        log.info("cloud: connecting to %s as %s", self.cfg.iot_endpoint, self.cfg.thing_name)
        # keepalive 30 s: a dead connection is noticed within about 45 s.
        self.client.connect_async(self.cfg.iot_endpoint, 8883, keepalive=30)
        self.client.loop_start()
        self.loop.call_every(self.cfg.heartbeat_s, self._heartbeat)
        self.loop.call_every(DETECTIONS_POLL_S, self._detections)

    def close(self) -> None:
        try:
            self.client.disconnect()
            self.client.loop_stop()
        except Exception:
            log.exception("cloud: error while disconnecting")

    def status(self) -> dict:
        return {
            "connected": self.connected,
            "endpoint": self.cfg.iot_endpoint,
            "connects": self._connects,
            "last_command": self._last_command,
            "last_snapshot": self._last_snapshot,
        }

    # -- paho callbacks (network thread): hand everything to the loop ----------------

    def _on_connect(self, client, userdata, flags, reason_code, properties=None) -> None:
        if reason_code.is_failure:
            log.warning("cloud: connect refused: %s", reason_code)
            return
        self._failing = False
        # Clean session: subscribe again on every connect.
        topics = [
            (self.t_commands, 1),
            (self.t_snapshots, 1),
            (self.t_get_accepted, 1),
            (self.t_get_rejected, 1),
            (self.t_update_rejected, 0),
        ]
        if self.live is not None:
            # Only when configured: IoT Core drops the whole connection if
            # the policy doesn't allow a topic, so a Pi deployed before the
            # Terraform change must not ask for it.
            topics.append((self.t_live, 1))
        if self.lan is not None:
            topics.append((self.t_config, 1))  # retained: delivered on every subscribe
        _, mid = client.subscribe(topics)
        self._sub_mid = mid
        self.loop.post(self._connected)

    def _on_connect_fail(self, client, userdata) -> None:
        # TLS, DNS or network trouble before MQTT even starts. paho keeps
        # retrying (1 s, doubling to 60 s); log once per streak, not each try.
        if not self._failing:
            self._failing = True
            log.warning("cloud: can't connect to %s; retrying", self.cfg.iot_endpoint)

    def _on_subscribe(self, client, userdata, mid, reason_codes, properties=None) -> None:
        if mid != self._sub_mid:
            return
        failed = [str(rc) for rc in reason_codes if rc.is_failure]
        if failed:
            # Usually the IoT policy doesn't allow a topic.
            log.error("cloud: subscribe refused (%s); check the IoT policy", ", ".join(failed))
        self.loop.post(self._subscribed)

    def _on_disconnect(self, client, userdata, flags, reason_code, properties=None) -> None:
        self.loop.post(lambda: self._disconnected(str(reason_code)))

    def _on_publish(self, client, userdata, mid, reason_code=None, properties=None) -> None:
        with self._audit_lock:
            cid = self._audit_mids.pop(mid, None)
        if cid is not None:
            self.loop.post(lambda: self._audit_acked(cid))

    def _on_message(self, client, userdata, message) -> None:
        received = self.clock.wall()
        topic, payload = message.topic, bytes(message.payload)
        self.loop.post(lambda: self._message(topic, payload, received))

    # -- loop thread ---------------------------------------------------------------

    def _connected(self) -> None:
        self.connected = True
        self._connects += 1
        log.info("cloud: connected (connect #%d)", self._connects)
        if self._wan_timer is not None:
            self._wan_timer.cancel()
            self._wan_timer = None
        records = self.wan.connected()
        for r in records:
            self._publish(self.t_wan, r)
        if records:
            self.wan.published(records)
        self._audit_sent.clear()  # unacknowledged ones go again
        self.flush_audit()

    def _subscribed(self) -> None:
        if not self._booted:
            # First connect since the daemon started: read the shadow once, then report.
            if self._get_timeout is not None:
                self._get_timeout.cancel()
            self._publish(self.t_get, {})
            self._get_timeout = self.loop.call_later(GET_TIMEOUT_S, self._get_timed_out)
        else:
            # Reconnected: the door may have moved while we were offline.
            self._report(full=True)

    def _disconnected(self, reason: str) -> None:
        if self.connected:
            log.warning("cloud: disconnected (%s); reconnecting", reason)
            self.wan.disconnected(reason)
            self._wan_timer = self.loop.call_later(1.0, self._wan_tick)
        self.connected = False

    def _wan_tick(self) -> None:
        """While down: ask (off the loop thread) whether the router answers."""
        self._wan_timer = None
        if not self.wan.down:
            return

        def ping() -> None:
            ok = self._router_check()
            self.loop.post(lambda: self.wan.record(ok))

        try:
            self._run_in_thread(ping)
        except Exception:
            log.exception("wan: couldn't start a router ping")
        self._wan_timer = self.loop.call_later(PING_S, self._wan_tick)

    def _message(self, topic: str, payload: bytes, received: float) -> None:
        if topic == self.t_commands:
            self._command(payload, received)
        elif topic == self.t_snapshots:
            self._snapshot_request(payload, received)
        elif topic == self.t_live:
            self._live_request(payload, received)
        elif topic == self.t_config:
            if self.lan is not None:
                if self.lan[0].receive(payload):
                    section = self.lan[0].doc.get("vision")
                    sightings.save_settings(Path(self.cfg.vision_settings), section)
                self._report(full=False)
        elif topic == self.t_get_accepted:
            self._shadow_loaded(payload)
        elif topic == self.t_get_rejected:
            # 404 on the first ever run: there is no shadow yet.
            log.info("cloud: no shadow to restore from (%s)", _short(payload))
            self._boot_done()
        elif topic == self.t_update_rejected:
            log.error("cloud: shadow update rejected: %s", _short(payload))

    # -- commands --------------------------------------------------------------------

    def _command(self, payload: bytes, received: float) -> None:
        now = self.clock.wall()
        try:
            cmd = parse_command(payload, now, self.cfg.command_max_ttl_s, self.cfg.clock_skew_s)
        except Rejected as rej:
            log.warning("cloud: dropped command %s: %s, %s", rej.command_id, rej.code, rej.message)
            # Ack even without a readable id ("id": null), so whoever sent it
            # (e.g. the console test client) sees why nothing happened.
            if rej.command_id is None or not self._seen_before(rej.command_id):
                self._ack(rej.command_id, False, rej.code, rej.message, received)
            return
        if self._seen_before(cmd.id):
            log.warning("cloud: dropped command %s: duplicate", cmd.id)
            return
        log.info(
            "cloud: command %s %s from %s (%.0f ms after issue)",
            cmd.id,
            cmd.intent,
            cmd.source,
            (received - cmd.issued_at) * 1000,
        )
        # Deliberately not wrapped in try/except: if the relay can't be released
        # the controller raises, and the daemon must exit (systemd pulls the pin low).
        if not self._booted and cmd.intent in ("close", "press") and not app_source(cmd.source):
            # Until the shadow has been read we don't know if voice close was
            # paused after a reversal before the restart. Only a few seconds.
            self._ack(
                cmd.id,
                False,
                "refused",
                "the garage just restarted; try again in a few seconds",
                received,
            )
            return
        result = self.controller.command(
            cmd.intent, cmd.source, remote=True, confirm_motion=cmd.confirm_motion
        )
        self._last_command = {"id": cmd.id, "intent": cmd.intent, "code": result.code, "at": now}
        extra = motion_fields(result.motion)
        self._ack(cmd.id, result.ok, result.code, result.message, received, extra)
        if result.code == "pressed":
            self._start_timing(cmd, received, extra)
        elif "motion_check_ms" in extra:
            # Refused by the camera (moving / no_camera): the check's own time
            # still goes to the MotionCheckMs metric.
            self._publish_timing({"id": cmd.id, "intent": cmd.intent, **extra})

    # -- per-hop timings -----------------------------------------------------------------

    def _start_timing(self, cmd: Command, received: float, extra: dict | None = None) -> None:
        self._flush_timing()  # an earlier press still waiting: send what it has
        t = {
            **(extra or {}),
            "id": cmd.id,
            "intent": cmd.intent,
            "api_at": cmd.api_at,
            "issued_at": cmd.issued_at,
            "received_at": received,
            "pulse_at": self.controller.pulse_at,
        }
        m = self.controller.machine
        if m.state in MOVING and not m.departed:
            # Started from an end: wait for the reed to let go (the door moving).
            self._timing = t
            self._timing_timeout = self.loop.call_later(
                self.cfg.start_timeout_s + 1, self._flush_timing
            )
        else:
            self._publish_timing(t)

    def _on_motion(self, at: float) -> None:
        if self._timing is not None:
            self._timing["moved_at"] = at
            self._flush_timing()

    def _flush_timing(self) -> None:
        if self._timing_timeout is not None:
            self._timing_timeout.cancel()
            self._timing_timeout = None
        if self._timing is not None:
            t, self._timing = self._timing, None
            self._publish_timing(t)

    def _publish_timing(self, t: dict) -> None:
        doc = {"id": t["id"], "intent": t["intent"], **hop_ms(t)}
        for key in ("motion_check", "motion_check_ms"):
            if key in t:
                doc[key] = t[key]
        log.info(
            "cloud: timings %s: %s",
            t["id"],
            ", ".join(f"{k} {v:g}" for k, v in doc.items() if k.endswith("_ms")),
        )
        if self.connected:
            self._publish(self.t_timings, doc)

    def _seen_before(self, cid: str) -> bool:
        now = self.clock.monotonic()
        for old in [k for k, until in self._seen.items() if until <= now]:
            del self._seen[old]
        if cid in self._seen:
            return True
        # Past this, the ttl check rejects a replay anyway.
        self._seen[cid] = now + self.cfg.command_max_ttl_s + self.cfg.clock_skew_s + 5
        return False

    def _ack(
        self,
        cid: str | None,
        ok: bool,
        code: str,
        message: str,
        received: float,
        extra: dict | None = None,
    ) -> None:
        self._publish(
            self.t_acks,
            {
                "id": cid,
                "ok": ok,
                "code": code,
                "message": message,
                "state": self.controller.machine.state.value,
                "received_at": round(received, 3),
                "done_at": round(self.clock.wall(), 3),
                **(extra or {}),
            },
        )

    # -- home access: the audit queue --------------------------------------------------

    def flush_audit(self) -> None:
        """Publish every queued LAN command not already on its way. Each stays
        queued until IoT Core acknowledges it (QoS 1), so a dropped connection
        just means it goes again: the audit table is keyed by command id."""
        if self.lan is None or not self.connected:
            return
        queue = self.lan[1]
        for entry in list(queue.entries):
            cid = entry.get("id")
            if not cid or cid in self._audit_sent:
                continue
            doc = queue.message(entry)
            try:
                with self._audit_lock:
                    info = self.client.publish(
                        self.t_audit, json.dumps(doc, separators=(",", ":")), qos=1
                    )
                    self._audit_mids[info.mid] = cid
            except Exception:
                log.exception("cloud: audit publish failed")
                return
            self._audit_sent.add(cid)
            log.info("cloud: LAN command %s uploaded to the audit log", cid)

    def _audit_acked(self, cid: str) -> None:
        self._audit_sent.discard(cid)
        if self.lan is not None:
            self.lan[1].done(cid)

    # -- live video --------------------------------------------------------------------

    def _live_request(self, payload: bytes, received: float) -> None:
        if self.live is None:
            return
        now = self.clock.wall()
        try:
            req = parse_live_request(
                payload, now, self.cfg.command_max_ttl_s, self.cfg.clock_skew_s
            )
        except Rejected as rej:
            log.warning("cloud: dropped live %s: %s, %s", rej.command_id, rej.code, rej.message)
            return
        if self._seen_before(req.id):
            return
        ok, code, message = self.live.request(fresh=req.action == "start", source=req.source)
        if req.action == "start":
            log.info(
                "cloud: live %s from %s: %s (%.0f ms after issue)",
                req.id,
                req.source,
                code,
                (received - req.issued_at) * 1000,
            )
            self._ack(req.id, ok, code, message, received)
        elif not ok:
            log.info("cloud: live renew %s: %s", req.id, code)

    # -- snapshots ---------------------------------------------------------------------

    def _snapshot_request(self, payload: bytes, received: float) -> None:
        now = self.clock.wall()
        try:
            req = parse_snapshot_request(
                payload, now, self.cfg.command_max_ttl_s, self.cfg.clock_skew_s
            )
        except Rejected as rej:
            log.warning("cloud: dropped snapshot %s: %s, %s", rej.command_id, rej.code, rej.message)
            if rej.command_id is None or not self._seen_before(rej.command_id):
                self._ack(rej.command_id, False, rej.code, rej.message, received)
            return
        if self._seen_before(req.id):
            log.warning("cloud: dropped snapshot %s: duplicate", req.id)
            return
        if self._snapshot_busy:
            log.info("cloud: snapshot %s refused: another one is in progress", req.id)
            self._ack(req.id, False, "busy", "taking another photo; try again", received)
            return
        log.info(
            "cloud: snapshot %s -> %s (%.0f ms after issue)",
            req.id,
            req.where(),
            (received - req.issued_at) * 1000,
        )
        self._snapshot_busy = True
        try:
            self._run_in_thread(lambda: self._take_snapshot(req, received))
        except Exception as exc:  # e.g. can't start a thread
            self._snapshot_busy = False
            log.exception("cloud: snapshot %s could not start", req.id)
            self._ack(req.id, False, "camera_error", f"couldn't start: {exc}", received)

    def _take_snapshot(self, req: SnapshotRequest, received: float) -> None:
        """Snapshot thread: photo, upload, then hand the result to the loop.
        Never raises; every outcome becomes an ack."""
        extra: dict = {}
        t0 = self.clock.monotonic()
        try:
            shot = self.controller.snapshot()
            t1 = self.clock.monotonic()
            extra["capture_ms"] = round((t1 - t0) * 1000)
            sent = self._upload(req.upload_url, Path(shot["path"]))
            extra["upload_ms"] = round((self.clock.monotonic() - t1) * 1000)
            extra["bytes"] = sent
            ok, code, message = True, "uploaded", f"photo uploaded ({sent // 1024} KB)"
        except UploadError as exc:
            ok, code, message = False, "upload_failed", str(exc)
        except Exception as exc:
            log.exception("cloud: snapshot %s failed", req.id)
            ok, code, message = False, "camera_error", f"camera: {exc}"[:200]
        self.loop.post(lambda: self._snapshot_done(req, ok, code, message, received, extra))

    def _snapshot_done(
        self, req: SnapshotRequest, ok: bool, code: str, message: str, received: float, extra: dict
    ) -> None:
        self._snapshot_busy = False
        level = logging.INFO if ok else logging.WARNING
        log.log(level, "cloud: snapshot %s: %s, %s %s", req.id, code, message, extra)
        self._last_snapshot = {"id": req.id, "code": code, "at": self.clock.wall()}
        self._ack(req.id, ok, code, message, received, extra)

    # -- shadow ------------------------------------------------------------------------

    def _shadow_loaded(self, payload: bytes) -> None:
        if self._booted:
            return
        try:
            reported = loads(payload)["state"]["reported"]
            state, since = reported["state"], number(reported["state_since"])
            if since is None:
                raise ValueError("state_since isn't a time")
            source, reason = str(reported["source"]), str(reported["reason"])
        except (ValueError, KeyError, TypeError) as exc:
            log.warning("cloud: shadow has no usable reported state (%s)", exc)
            self._boot_done()
            return
        m = self.controller.machine
        if self.controller.restore(state, since, source, reason):
            log.info("cloud: door still %s as the shadow says; keeping state_since", state)
        else:
            log.info(
                "cloud: shadow said %s, door is %s; starting a fresh state_since", state, m.state
            )
        self._boot_done()

    def _get_timed_out(self) -> None:
        log.warning("cloud: no shadow reply in %g s; reporting without it", GET_TIMEOUT_S)
        self._boot_done()

    def _boot_done(self) -> None:
        if self._booted:
            return
        self._booted = True
        if self._get_timeout is not None:
            self._get_timeout.cancel()
            self._get_timeout = None
        self._report(full=True)

    def _on_transition(self, t: Transition) -> None:
        self._publish_move(t)
        # Until the boot check is done, hold reports so the shadow's old
        # state_since isn't overwritten before it's been read.
        if self._booted:
            self._report(full=False)

    def _publish_move(self, t: Transition) -> None:
        move = move_record(t)
        if move is None:
            return
        if not self.clock.synced():
            # Just booted and no NTP yet: the time would be wrong, and with it
            # the outdoor temperature the move is compared at.
            log.info("cloud: move not recorded: the clock isn't set yet")
            return
        if (cpu := self.health.cpu_c()) is not None:
            move["cpu_c"] = cpu
        # Also while offline: paho keeps a QoS 1 message and sends it once
        # it's connected again (a garaged restart before that loses it).
        self._publish(self.t_moves, move)

    def _detections(self) -> None:
        # Kept in the outbox while offline, or until the clock is right.
        if not self.connected or not self.clock.synced():
            return
        for doc in self.outbox.fresh():
            log.info("cloud: %s %s, score %.2f", doc["kind"], doc["id"], doc["score"])
            self._publish(self.t_detections, doc)

    def _on_clock_jump(self) -> None:
        # state_since moved with the clock: put the corrected one in the shadow.
        if self._booted:
            self._report(full=False)

    def _heartbeat(self) -> None:
        if self._booted:
            self._report(full=False)

    def _report(self, full: bool) -> None:
        if not self.connected:
            return  # sent in full on the next connect
        s = self.controller.status()
        reported = {
            "state": s["state"],
            "state_since": round(s["state_since"], 3),
            "source": s["source"],
            "reason": s["reason"],
            "fault": s["fault"],  # None deletes the key from the shadow
            "reeds": s["reeds"],
            "hardware": s["hardware"],
            "version": s["version"],
            "close_paused": s["close_paused"],
            "health": {
                **self.health.sample(),
                "mqtt_connects": self._connects,
                **camera_health(s.get("camera")),
                **sightings.health(self._vision_status, self.clock.wall()),
            },
            "reported_at": round(self.clock.wall(), 3),
        }
        if self.lan is not None:
            reported["lan"] = self.lan[2]()
        state: dict = {"reported": reported}
        if full:
            state["desired"] = None  # remove any desired state; the Pi never uses it
        self._publish(self.t_update, {"state": state})

    def _publish(self, topic: str, doc: dict) -> None:
        try:
            self.client.publish(topic, json.dumps(doc, separators=(",", ":")), qos=1)
        except Exception:
            # Never let a cloud problem stop the door's own loop.
            log.exception("cloud: publish to %s failed", topic)


# Hops, from the timestamps of one press: (name, from, to).
HOPS = (
    ("lambda_ms", "api_at", "issued_at"),  # API Gateway in -> Lambda publishes
    ("mqtt_ms", "issued_at", "received_at"),  # publish -> Pi receives
    ("pi_ms", "received_at", "pulse_at"),  # Pi receives -> relay closes
    ("motion_ms", "pulse_at", "moved_at"),  # relay -> reed lets go (door moving)
    ("tap_to_relay_ms", "api_at", "pulse_at"),
    ("tap_to_motion_ms", "api_at", "moved_at"),
)


def hop_ms(t: dict) -> dict:
    """Milliseconds for each hop whose two timestamps are both known."""
    out = {}
    for name, a, b in HOPS:
        if t.get(a) is not None and t.get(b) is not None:
            out[name] = round((t[b] - t[a]) * 1000, 1)
    return out


def move_record(t: Transition) -> dict | None:
    """The `moves` message for a transition, or None if it doesn't end a move.

    An arrival counts whether or not it was a full run (it's part of a cycle),
    but only a full run has travel_s. A reversal isn't one: the door is back
    where it started. Neither is FAULT -> an end (a reed that came right).
    source is only the kind (app, voice, google, local, cli): these records
    are kept for good, and who pressed is the activity log's business."""
    if t.reason == "arrived" and t.new in (DoorState.CLOSED, DoorState.OPEN):
        if t.old == DoorState.FAULT:
            return None
        direction = "up" if t.new == DoorState.OPEN else "down"
    elif t.reason == "travel_timeout":
        direction = "up" if t.old == DoorState.OPENING else "down"
    else:
        return None
    out = {
        "at": round(t.at, 3),
        "dir": direction,
        "result": t.reason,
        "source": t.source.split(" (", 1)[0],
        "version": __version__,
    }
    if t.travel_s is not None:
        out["travel_s"] = round(t.travel_s, 3)
    return out


def motion_fields(motion: dict | None) -> dict:
    """The motion check's part of an ack and of the timings message:
    motion_check (still / moving / unavailable / skipped) and, when the
    check ran, motion_check_ms and its scores (docs/iot.md)."""
    if not motion:
        return {}
    out: dict = {"motion_check": motion["result"]}
    if motion["result"] != "skipped":
        out["motion_check_ms"] = round(motion.get("ms", 0.0), 1)
        scores = {k: motion.get(k) for k in ("blur", "travel", "lag_px", "gap_s", "reason")}
        out["motion"] = {k: v for k, v in scores.items() if v not in (None, "")}
    return out


def camera_health(cam: dict | None) -> dict:
    """camera_fps and camera_restarts for the shadow's health (an always-on
    camera only)."""
    if not cam or cam.get("mode") != "always_on":
        return {}
    out = {"camera_fps": cam.get("fps") if cam.get("running") else 0.0}
    out["camera_restarts"] = cam.get("restarts", 0)
    return out


def _short(payload: bytes) -> str:
    text = payload[:200].decode("utf-8", "replace")
    return text + ("..." if len(payload) > 200 else "")
