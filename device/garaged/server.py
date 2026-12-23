"""The control socket that garagectl talks to.

One JSON object per line each way. Requests:
  {"op": "status"}
  {"op": "command", "intent": "open|close|stop|press", "source": "cli"}
  {"op": "snapshot"}
  {"op": "log"}                       door events since the daemon started
  {"op": "live", "action": "start|stop|status"}   live video (when configured)
  {"op": "sim", "action": "wall|reverse|set", "position": "closed|open|middle"}  (fake hardware)

On the Pi it is a Unix socket, readable by the `garaged` group only. A
"tcp:127.0.0.1:PORT" address is accepted for laptop runs, loopback only.
"""

from __future__ import annotations

import json
import logging
import os
import socket
import socketserver
import threading
from typing import TYPE_CHECKING, Any

from .controller import Controller

if TYPE_CHECKING:
    from .live import LiveStream

log = logging.getLogger("garaged.server")

MAX_REQUEST = 4096
LOOP_TIMEOUT_S = 10.0
SIM_POSITIONS = {"closed": 0.0, "open": 1.0, "middle": 0.5}


def parse_address(address: str) -> tuple[str, Any]:
    if address.startswith("tcp:"):
        host, _, port = address[4:].rpartition(":")
        if host not in ("127.0.0.1", "localhost", "::1"):
            raise ValueError("the control socket only listens on loopback")
        return "tcp", (host, int(port))
    if address.startswith("unix:"):
        address = address[5:]
    if not hasattr(socket, "AF_UNIX"):
        raise ValueError("this Python has no Unix sockets; use tcp:127.0.0.1:PORT")
    return "unix", address


def request(address: str, payload: dict, timeout: float = 15.0) -> dict:
    kind, where = parse_address(address)
    family = socket.AF_INET if kind == "tcp" else socket.AF_UNIX
    with socket.socket(family, socket.SOCK_STREAM) as sock:
        sock.settimeout(timeout)
        sock.connect(where)
        sock.sendall(json.dumps(payload).encode() + b"\n")
        with sock.makefile("rb") as f:
            line = f.readline()
    if not line:
        raise ConnectionError("daemon closed the connection without answering")
    return json.loads(line)


class _Handler(socketserver.StreamRequestHandler):
    server: _UnixServer | _TcpServer

    def handle(self) -> None:
        line = self.rfile.readline(MAX_REQUEST + 1)
        if not line:
            return
        if not line.endswith(b"\n") and len(line) <= MAX_REQUEST:
            # The client went away mid-request (garaged-lan killed, say):
            # half a command is never acted on, however much of it arrived.
            log.info("socket: request cut off (%d bytes, no newline); ignored", len(line))
            return
        try:
            if len(line) > MAX_REQUEST:
                raise ValueError("request too long")
            req = json.loads(line)
            if not isinstance(req, dict):
                raise ValueError("request must be a JSON object")
            reply = self.server.control.handle(req)
        except Exception as exc:
            log.warning("bad request: %s", exc)
            reply = {"ok": False, "code": "error", "message": str(exc)}
        try:
            self.wfile.write(json.dumps(reply).encode() + b"\n")
        except (BrokenPipeError, ConnectionResetError):
            # It asked and left before the answer. What it asked for is done
            # (a command stays done, and is audited); only the reply is lost.
            log.info("socket: client left before the answer (op %s)", req_op(line))


def req_op(line: bytes) -> str:
    try:
        return str(json.loads(line).get("op"))
    except (ValueError, AttributeError):
        return "?"


if hasattr(socketserver, "UnixStreamServer"):  # not on Windows

    class _UnixServer(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
        daemon_threads = True
        control: ControlServer


class _TcpServer(socketserver.ThreadingMixIn, socketserver.TCPServer):
    daemon_threads = True
    allow_reuse_address = True
    control: ControlServer


class ControlServer:
    def __init__(
        self, address: str, controller: Controller, live: LiveStream | None = None
    ) -> None:
        self.controller = controller
        self.live = live
        self.loop = controller.loop
        kind, where = parse_address(address)
        if kind == "unix":
            if os.path.exists(where):
                os.unlink(where)  # left over from a previous run
            self._server = _UnixServer(where, _Handler)
            os.chmod(where, 0o660)  # the daemon user and the garaged group
        else:
            self._server = _TcpServer(where, _Handler)
        self._server.control = self
        self._path = where if kind == "unix" else None
        self._thread: threading.Thread | None = None
        self.address = address

    def start(self) -> None:
        self._thread = threading.Thread(
            target=self._server.serve_forever, name="control-socket", daemon=True
        )
        self._thread.start()
        log.info("control socket on %s", self.address)

    def close(self) -> None:
        self._server.shutdown()
        self._server.server_close()
        if self._path and os.path.exists(self._path):
            os.unlink(self._path)

    # Runs on a socket thread. Door work goes to the loop thread; snapshots don't.
    def handle(self, req: dict) -> dict:
        op = req.get("op")
        ctl = self.controller
        if op == "status":
            return {"ok": True, **self._on_loop(ctl.status)}
        if op == "command":
            intent = req.get("intent")
            source = req.get("source", "cli")
            result = self._on_loop(lambda: ctl.command(intent, source))  # local: never asks
            return result.to_dict()
        if op == "log":
            return {"ok": True, "events": self._on_loop(ctl.log)}
        if op == "snapshot":
            return {"ok": True, **ctl.snapshot()}
        if op == "sim":
            return self._sim(req)
        if op == "live":
            return self._live(req)
        raise ValueError(f"unknown op {op!r}")

    def _live(self, req: dict) -> dict:
        live = self.live
        if live is None:
            return {"ok": False, "code": "live_off", "message": "live video isn't configured"}
        action = req.get("action")
        if action == "start":
            ok, code, message = self._on_loop(lambda: live.request(fresh=True, source="cli"))
            return {"ok": ok, "code": code, "message": message}
        if action == "stop":
            self._on_loop(lambda: live.stop("garagectl live stop"))
            return {"ok": True, "code": "stopping", "message": "stopping live video"}
        if action == "status":
            return {"ok": True, **self._on_loop(live.status)}
        raise ValueError("live action must be start, stop or status")

    def _on_loop(self, fn):
        return self.loop.submit(fn).result(timeout=LOOP_TIMEOUT_S)

    def _sim(self, req: dict) -> dict:
        door = self.controller.hw.sim
        if door is None:
            raise ValueError("sim only works with fake hardware")
        action = req.get("action")
        if action == "wall":
            fn = door.press  # someone pressed the wall button (garaged doesn't know)
        elif action == "reverse":
            fn = door.reverse  # photo eye trips while closing
        elif action == "set":
            position = req.get("position")
            if position not in SIM_POSITIONS:
                raise ValueError(f"position must be one of {', '.join(SIM_POSITIONS)}")
            p = SIM_POSITIONS[position]

            def fn() -> None:
                door.set_position(p)

        else:
            raise ValueError("sim action must be wall, reverse or set")
        self._on_loop(fn)
        return {"ok": True, "message": f"sim {action} done"}
