"""Home access: the door over home Wi-Fi when the internet is down (docs/lan.md).

garaged-lan (Go, its own user, no GPIO) does the WebRTC and the passkeys.
garaged's part is here:

- AclStore: the allow-list. It arrives on the retained topic
  `<prefix>/config` (the Pi may subscribe there, never publish), is checked
  and saved atomically for garaged-lan to read, and goes stale after
  lan_acl_max_age_s without a refresh. The age is counted on the monotonic
  clock and saved every few minutes, never from the wall clock: the outage
  most likely to need this, a power cut, also leaves the clock wrong.
- AuditQueue: every LAN command and its result, kept on disk (capped) until
  it has been published on `<prefix>/audit`; IoT rules write it to the audit
  table, keyed by the command id, so a resend just rewrites the same items.
- LanServer: the second Unix socket, for garaged-lan only (group
  garaged-lan). It accepts `status` and `command`, nothing else. A command
  names the person and their key; garaged checks both against its own copy
  of the list (and its freshness) before the controller sees it, and the
  controller applies every door rule as for a tap in the app.
"""

from __future__ import annotations

import json
import logging
import os
import re
import socket
import threading
from collections.abc import Callable
from pathlib import Path
from typing import Any

from .clock import Clock
from .controller import INTENTS, Controller
from .untrusted import loads, number, read_json

log = logging.getLogger("garaged")

ACL_VERSION = 1
MAX_ACL = 256 * 1024
MAX_IDENTITY = 4096
AGE_SAVE_S = 600.0  # how often the list's age is written down
CMD_ID_RE = re.compile(r"h-[A-Za-z0-9_-]{8,62}")
B64URL_RE = re.compile(r"[A-Za-z0-9_-]+")
BOOT_ID = Path("/proc/sys/kernel/random/boot_id")
SEEN_S = 600.0  # a command id is refused again for this long


def boot_id() -> str:
    try:
        return BOOT_ID.read_text().strip()
    except OSError:
        return ""


def _write_atomic(path: Path, data: bytes, mode: int, group: str = "") -> None:
    tmp = path.with_name(path.name + ".tmp")
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, mode)
    try:
        os.write(fd, data)
        os.fsync(fd)
    finally:
        os.close(fd)
    os.chmod(tmp, mode)  # the umask may have taken bits off
    if group:
        _chgrp(tmp, group)
    os.replace(tmp, path)


def _chgrp(path: Path | str, group: str) -> None:
    try:
        import grp

        os.chown(path, -1, grp.getgrnam(group).gr_gid)
    except (ImportError, KeyError, PermissionError, OSError) as exc:
        log.debug("lan: can't give %s to group %s: %s", path, group, exc)


def parse_acl(payload: bytes) -> dict:
    """Check an allow-list the way garaged-lan will (device/lan/internal/acl):
    anything it would refuse is refused here, before it's saved."""
    if len(payload) > MAX_ACL:
        raise ValueError(f"allow-list too big ({len(payload)} bytes)")
    doc = loads(payload)
    if not isinstance(doc, dict) or doc.get("v") != ACL_VERSION:
        raise ValueError("not a version-1 allow-list")
    rp, origin = doc.get("rp_id"), doc.get("origin")
    # https://<rp_id>; or plain http on localhost, which WebAuthn also allows
    # and only a test on one machine uses (as device/lan/internal/acl).
    local = (
        rp == "localhost"
        and isinstance(origin, str)
        and re.fullmatch(r"http://localhost(:\d{1,5})?", origin)
    )
    if not isinstance(rp, str) or not rp or (origin != f"https://{rp}" and not local):
        raise ValueError("rp_id and origin must be set, origin https://<rp_id>")
    at = number(doc.get("published_at"))
    if at is None or at < 0:
        raise ValueError("published_at must be a time")
    people = doc.get("people")
    if not isinstance(people, list):
        raise ValueError("people must be a list")
    for p in people:
        if not isinstance(p, dict):
            raise ValueError("a person isn't an object")
        for field in ("sub", "name"):
            if not isinstance(p.get(field), str) or not p[field]:
                raise ValueError(f"a person without a {field}")
        if p.get("status") not in ("active", "restricted"):
            raise ValueError(f"{p['name']}: status must be active or restricted")
        keys = p.get("keys", [])
        if not isinstance(keys, list):
            raise ValueError(f"{p['name']}: keys must be a list")
        for k in keys:
            if not isinstance(k, dict):
                raise ValueError(f"{p['name']}: a key isn't an object")
            for field in ("id", "spki"):
                v = k.get(field)
                if not isinstance(v, str) or not B64URL_RE.fullmatch(v):
                    raise ValueError(f"{p['name']}: bad key {field}")
    return doc


class AclStore:
    """The allow-list on disk, and how old it is."""

    def __init__(self, directory: Path, clock: Clock, max_age_s: float, group: str = "") -> None:
        self.dir = directory
        self.path = directory / "acl.json"
        self.age_path = directory / "acl-age.json"
        self.clock = clock
        self.max_age_s = max_age_s
        self.group = group
        self.doc: dict | None = None
        # The age when this run started, and when (monotonic) it started
        # counting from there. None: unknown, so stale until the cloud
        # sends the list again.
        self._base_age: float | None = None
        self._base_mono = clock.monotonic()
        self._load()

    def _load(self) -> None:
        try:
            self.doc = parse_acl(self.path.read_bytes())
        except FileNotFoundError:
            return
        except (OSError, ValueError) as exc:
            log.warning("lan: saved allow-list unusable (%s); waiting for the cloud's", exc)
            return
        try:
            age = number(loads(self.age_path.read_bytes())["age_s"])
            if age is None:
                raise ValueError("age_s isn't a number")
            if age >= 0:
                self._base_age = age
        except (OSError, ValueError, KeyError, TypeError):
            log.warning("lan: allow-list age unknown; it counts as stale until the cloud sends it")
        log.info(
            "lan: allow-list with %d people, %s old",
            len(self.doc.get("people", [])),
            "unknown" if self._base_age is None else f"{self._base_age / 3600:.1f} h",
        )

    def receive(self, payload: bytes) -> bool:
        """A list from the config topic. Saved and fresh if it checks out."""
        try:
            doc = parse_acl(payload)
        except (ValueError, UnicodeDecodeError) as exc:
            log.error("lan: refused an allow-list from the cloud: %s", exc)
            return False
        # Each change in the cloud publishes a whole list, stamped before it
        # read the people table. Two changes close together can publish out
        # of order, and the older list may still hold a phone that was just
        # removed: keep the newest. (The same list again, as on every
        # reconnect, is fine: it says the cloud still stands by it.)
        have = (self.doc or {}).get("published_at")
        if isinstance(have, int | float) and doc["published_at"] < have:
            log.warning(
                "lan: ignored an older allow-list (stamped %.3f; have %.3f)",
                doc["published_at"],
                have,
            )
            return False
        try:
            self.dir.mkdir(parents=True, exist_ok=True)
            data = json.dumps(doc, separators=(",", ":")).encode()
            _write_atomic(self.path, data, 0o640, self.group)
        except OSError as exc:
            # Carry on with it in memory: garaged checks every command against
            # this copy, so someone just removed is refused even while
            # garaged-lan still reads the old file. Never raise here: the list
            # is retained, so it would stop the daemon on every connect.
            log.error("lan: couldn't save the allow-list: %s", exc)
        self.doc = doc
        self._base_age, self._base_mono = 0.0, self.clock.monotonic()
        self.save_age()
        log.info("lan: allow-list updated: %d people", len(doc["people"]))
        return True

    def age_s(self) -> float | None:
        if self.doc is None or self._base_age is None:
            return None
        return self._base_age + (self.clock.monotonic() - self._base_mono)

    def fresh(self) -> bool:
        age = self.age_s()
        return age is not None and age <= self.max_age_s

    def save_age(self) -> None:
        """Every few minutes, so a restart (or a power cut) resumes about
        where it was. Time with the Pi off isn't counted: its clock can't
        be trusted to say how long that was."""
        age = self.age_s()
        if age is None:
            return
        try:
            self.dir.mkdir(parents=True, exist_ok=True)
            _write_atomic(
                self.age_path, json.dumps({"age_s": round(age, 1)}).encode(), 0o640, self.group
            )
        except OSError as exc:
            log.warning("lan: couldn't save the allow-list age: %s", exc)

    def find(self, sub: str, key_id: str) -> dict | None:
        """The person with this sub, if they hold this key."""
        for p in (self.doc or {}).get("people", []):
            if p.get("sub") == sub and any(k.get("id") == key_id for k in p.get("keys", [])):
                return p
        return None

    def summary(self) -> dict:
        age = self.age_s()
        people = (self.doc or {}).get("people", [])
        return {
            "present": self.doc is not None,
            "fresh": self.fresh(),
            "age_s": None if age is None else round(age),
            "max_age_s": self.max_age_s,
            "people": len(people),
            "keys": sum(len(p.get("keys", [])) for p in people),
        }


def _audit_entry(line: bytes) -> dict | None:
    """One line of the audit file, or None if it can't be uploaded."""
    try:
        entry = loads(line)
    except ValueError:  # not JSON, or not UTF-8
        return None
    if not isinstance(entry, dict) or not isinstance(entry.get("id"), str):
        return None
    return entry if isinstance(entry.get("at"), int | float) else None


class AuditQueue:
    """LAN commands waiting to go to the cloud's audit log, oldest first.
    One JSON line each, on disk, so a restart or a power cut keeps them."""

    def __init__(
        self, path: Path, clock: Clock, cap: int = 10_000, boot: Callable[[], str] = boot_id
    ) -> None:
        self.path = path
        self.clock = clock
        self.cap = cap
        self.boot = boot()
        self.entries: list[dict] = []
        self.dropped = 0
        self._load()
        if self.entries:
            log.info("lan: %d LAN commands waiting to be uploaded", len(self.entries))

    def _load(self) -> None:
        try:
            data = self.path.read_bytes()
        except FileNotFoundError:
            return
        except OSError as exc:
            log.warning("lan: audit queue unreadable: %s", exc)
            return
        # A power cut can leave half a line at the end, or junk.
        damaged = bool(data) and not data.endswith(b"\n")
        for line in data.splitlines():
            entry = _audit_entry(line)
            if entry is None:
                damaged = True
                log.warning("lan: skipped a damaged audit line")
            else:
                self.entries.append(entry)
        if damaged:
            self._rewrite()  # or the next entry would be appended to the half line

    def add(self, entry: dict) -> None:
        # The wall clock's offset from the monotonic one right now: if the
        # clock is stepped later (NTP after a power cut), message() moves the
        # times by the difference.
        offset = self.clock.wall() - self.clock.monotonic()
        entry = {**entry, "boot": self.boot, "offset": round(offset, 3)}
        self.entries.append(entry)
        if len(self.entries) > self.cap:
            drop = len(self.entries) - self.cap
            self.entries = self.entries[drop:]
            self.dropped += drop
            log.warning("lan: audit queue full: dropped the oldest %d", drop)
            self._rewrite()
            return
        try:
            self.path.parent.mkdir(parents=True, exist_ok=True)
            with open(self.path, "a") as f:
                f.write(json.dumps(entry, separators=(",", ":")) + "\n")
                f.flush()
                os.fsync(f.fileno())
        except OSError as exc:
            log.error("lan: couldn't save an audit entry: %s", exc)

    def done(self, cid: str) -> None:
        before = len(self.entries)
        self.entries = [e for e in self.entries if e.get("id") != cid]
        if len(self.entries) != before:
            self._rewrite()

    def _rewrite(self) -> None:
        try:
            data = "".join(json.dumps(e, separators=(",", ":")) + "\n" for e in self.entries)
            _write_atomic(self.path, data.encode(), 0o640)
        except OSError as exc:
            log.error("lan: couldn't rewrite the audit queue: %s", exc)

    def message(self, entry: dict) -> dict:
        """What goes on the audit topic. Times are made exact here: in the
        same boot, from the monotonic clock and a wall clock that's right by
        now (TLS to IoT Core needs it); from an earlier boot, the wall time
        written then, marked approximate (the clock may not have been set)."""
        out = {k: v for k, v in entry.items() if k not in ("boot", "offset")}
        if (
            entry.get("boot") == self.boot
            and self.boot
            and isinstance(entry.get("offset"), int | float)
        ):
            shift = self.clock.wall() - self.clock.monotonic() - entry["offset"]
            for k in ("at", "received_at", "done_at"):
                if isinstance(out.get(k), int | float):
                    out[k] = round(out[k] + shift, 3)
            out["approx"] = False
        else:
            out["approx"] = True
        out["api_at"] = out.pop("at")
        return out


class LanControl:
    """What the LAN socket does: `status` and `command`, nothing else."""

    def __init__(
        self,
        controller: Controller,
        acl: AclStore,
        queue: AuditQueue,
        clock: Clock,
        cloud_connected: Callable[[], bool] = lambda: False,
        on_audit: Callable[[], None] = lambda: None,
    ) -> None:
        self.controller = controller
        self.loop = controller.loop
        self.acl = acl
        self.queue = queue
        self.clock = clock
        self.cloud_connected = cloud_connected
        self.on_audit = on_audit
        self._seen: dict[str, float] = {}
        self._lock = threading.Lock()  # socket threads: one command at a time

    # Socket thread.
    def handle(self, req: dict) -> dict:
        op = req.get("op")
        if op == "status":
            return self.loop.submit(self._status).result(timeout=10)
        if op == "command":
            with self._lock:
                return self.loop.submit(lambda: self._command(req)).result(timeout=15)
        return {"ok": False, "code": "error", "message": "only status and command"}

    # Loop thread from here on.
    def _status(self) -> dict:
        s = self.controller.status()
        return {
            "ok": True,
            "state": s["state"],
            "state_since": s["state_since"],
            "source": s["source"],
            "reason": s["reason"],
            "close_paused": s["close_paused"],
            "cloud": self.cloud_connected(),
            "acl": self.acl.summary(),
        }

    def _command(self, req: dict) -> dict:
        received = self.clock.wall()
        cid, intent = req.get("id"), req.get("intent")
        sub, key = req.get("person"), req.get("key")
        if not isinstance(cid, str) or not CMD_ID_RE.fullmatch(cid) or intent not in INTENTS:
            return {"ok": False, "code": "error", "message": "bad id or intent"}
        if not isinstance(sub, str) or not isinstance(key, str):
            return {"ok": False, "code": "error", "message": "person and key are required"}
        if self._seen_before(cid):
            return {"ok": False, "code": "error", "message": "that command was already sent"}
        if not self.acl.fresh():
            return {
                "ok": False,
                "code": "stale",
                "message": "the list of people is too old to trust",
            }
        person = self.acl.find(sub, key)
        if person is None:
            return {"ok": False, "code": "forbidden", "message": "this phone isn't on the list"}
        if person.get("status") != "active":
            return {"ok": False, "code": "forbidden", "message": "your garage access is paused"}
        name = str(person["name"])[:40]
        source = f"app ({name}, at home)"
        result = self.controller.command(
            intent, source, remote=True, confirm_motion=req.get("confirm_motion") is True
        )
        out: dict[str, Any] = result.to_dict()
        out.pop("motion", None)
        pulse = self.controller.pulse_at
        if result.code == "pressed" and pulse is not None and pulse >= received:
            out["relay_ms"] = round((pulse - received) * 1000, 1)
        done = self.clock.wall()
        self.queue.add(
            {
                "id": cid,
                "intent": intent,
                "actor": name,
                "person": sub,
                "key": key,
                "source": source,
                "via": "lan",
                "at": received,
                "received_at": received,
                "done_at": done,
                "ok": result.ok,
                "code": result.code,
                "message": result.message,
                "state": result.state,
            }
        )
        self.on_audit()
        return out

    def _seen_before(self, cid: str) -> bool:
        now = self.clock.monotonic()
        for old in [k for k, until in self._seen.items() if until <= now]:
            del self._seen[old]
        if cid in self._seen:
            return True
        self._seen[cid] = now + SEEN_S
        return False


class LanServer:
    """The second socket. Only garaged-lan can connect: the socket is group
    garaged-lan, 0660, in /run/garaged (0751, so others can pass through
    to it but can't list it or open garaged.sock, which is 0660 garaged)."""

    def __init__(self, address: str, control: LanControl, group: str = "") -> None:
        from .server import _Handler, _UnixServer  # Unix only

        if os.path.exists(address):
            os.unlink(address)
        self._server = _UnixServer(address, _Handler)
        os.chmod(address, 0o660)
        if group:
            _chgrp(address, group)
        self._server.control = control  # type: ignore[assignment]
        self.address = address

    def start(self) -> None:
        threading.Thread(target=self._server.serve_forever, name="lan-socket", daemon=True).start()
        log.info("lan: socket on %s", self.address)

    def close(self) -> None:
        self._server.shutdown()
        self._server.server_close()
        if os.path.exists(self.address):
            os.unlink(self.address)


def lan_ip() -> str | None:
    """The address the Pi uses for its default route (the home network). A
    UDP connect sends nothing; it just picks the route."""
    try:
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
            s.connect(("192.0.2.1", 9))  # TEST-NET-1: never answered, never sent
            ip = s.getsockname()[0]
            return ip if ip != "0.0.0.0" else None
    except OSError:
        return None


def read_identity(path: Path) -> dict | None:
    """garaged-lan's public half: its certificate fingerprint and port.
    garaged-lan listens on the network, so its file is read like a stranger's."""
    try:
        doc = read_json(path, MAX_IDENTITY)
    except (OSError, ValueError):
        return None
    fp, port = doc.get("fingerprint"), doc.get("port")
    if not isinstance(fp, str) or not re.fullmatch(r"([0-9A-F]{2}:){31}[0-9A-F]{2}", fp):
        return None
    if isinstance(port, bool) or not isinstance(port, int) or not 1 <= port <= 65535:
        return None
    return {"fingerprint": fp, "port": port}


def shadow_section(identity_path: Path, acl: AclStore, queue: AuditQueue) -> dict:
    """`lan` in the shadow: where the app finds the Pi on home Wi-Fi."""
    out: dict[str, Any] = {"acl": acl.summary(), "queued": len(queue.entries)}
    ident = read_identity(identity_path)
    if ident is not None:
        out.update(ident)
        out["ip"] = lan_ip()
        out["host"] = f"{socket.gethostname()}.local"
    return out


__all__ = ["AclStore", "AuditQueue", "LanControl", "LanServer", "parse_acl", "shadow_section"]
