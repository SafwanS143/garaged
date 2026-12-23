"""garaged: the garage door daemon.

garaged                         # reads /etc/garaged/garaged.toml if it exists
garaged --fake                  # simulated door, e.g. on the laptop
garaged --config path.toml --socket tcp:127.0.0.1:7878
"""

from __future__ import annotations

import argparse
import logging
import os
import signal
import sys
from pathlib import Path

from . import __version__, config, fake, sdnotify
from .clock import RealClock
from .controller import Controller
from .loop import EventLoop
from .server import ControlServer

log = logging.getLogger("garaged")


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="garaged", description="Garage door daemon")
    parser.add_argument(
        "--config", type=Path, help=f"settings file (default {config.DEFAULT_CONFIG})"
    )
    parser.add_argument("--fake", action="store_true", help="simulated door instead of GPIO")
    parser.add_argument("--socket", help="control socket path, or tcp:127.0.0.1:PORT")
    parser.add_argument("--sim-start", choices=["closed", "open", "middle"], help="fake door start")
    parser.add_argument("--debug", action="store_true")
    args = parser.parse_args(argv)

    fmt = "%(levelname)s %(message)s"
    if "INVOCATION_ID" not in os.environ:  # not under systemd (the journal adds timestamps)
        fmt = "%(asctime)s " + fmt
    logging.basicConfig(
        level=logging.DEBUG if args.debug else logging.INFO,
        format=fmt,
        stream=sys.stderr,
    )

    path = args.config
    if path is None and config.DEFAULT_CONFIG.exists():
        path = config.DEFAULT_CONFIG
    cfg = config.load(
        path,
        hardware="fake" if args.fake else None,
        socket=args.socket,
        sim_start=args.sim_start,
    )
    log.info("garaged %s starting (%s hardware, config %s)", __version__, cfg.hardware, path)

    clock = RealClock()
    loop = EventLoop(clock)
    if cfg.hardware == "real":
        from . import real

        hw = real.build(cfg)
    else:
        hw = fake.build(
            loop,
            clock,
            travel_s=cfg.sim_travel_s,
            start=cfg.sim_start,
            closing_press=cfg.closing_press,
        )

    server = None
    link = None
    live = None
    lan_server = None
    try:
        controller = Controller(cfg, hw, loop, clock)
        controller.start()
        start_camera(cfg, hw, controller, clock)
        live = make_live(cfg, hw, controller, loop, clock)
        server = ControlServer(cfg.socket, controller, live)
        server.start()
        lan = make_lan(cfg, controller, loop, clock)
        link = start_cloud(cfg, controller, loop, clock, live, lan[:3] if lan else None)
        if lan is not None:
            lan_server = start_lan_socket(cfg, lan[3], link)

        def on_signal(signum, _frame) -> None:
            log.info("got %s, stopping", signal.Signals(signum).name)
            loop.stop()

        signal.signal(signal.SIGTERM, on_signal)
        signal.signal(signal.SIGINT, on_signal)

        interval = sdnotify.watchdog_interval()
        if interval:
            # Sent from the loop thread: if the loop hangs, the pings stop and
            # systemd kills and restarts the daemon.
            loop.call_every(interval, lambda: sdnotify.notify("WATCHDOG=1"))
        controller.listeners.append(lambda t: sdnotify.notify(f"STATUS=door {t.new}"))
        sdnotify.notify(f"READY=1\nSTATUS=door {controller.machine.state}")

        loop.run_forever()
    finally:
        sdnotify.notify("STOPPING=1")
        # Relay off whatever happened; systemd's ExecStopPost also forces the
        # relay pin low after the process has gone.
        try:
            hw.relay.off()
        except Exception:
            log.exception("could not switch the relay off")
        if live is not None:
            try:
                live.close()  # camera released, helper stopped
            except Exception:
                log.exception("could not stop live video")
        if link is not None:
            link.close()
        if lan_server is not None:
            lan_server.close()
        if server is not None:
            server.close()
        try:
            hw.camera.close()
        except Exception:
            log.exception("could not close the camera")
        hw.close()
        log.info("stopped")
    return 0


def start_camera(cfg: config.Config, hw, controller: Controller, clock) -> None:
    """The always-on camera, its frame ring and the motion check. If the ring
    can't be made, the camera still serves snapshots and live video, and the
    motion check says the camera is unavailable."""
    controller.status_extras["camera"] = hw.camera.stats
    if not cfg.camera_always_on:
        hw.camera.start_frames(None, controller.frame_state)  # logs that it's on demand
        return
    from .frames import FrameRing
    from .motion import Blur, Checker, Params

    try:
        ring = FrameRing.create(
            cfg.frames_path, cfg.live_width, cfg.live_height, cfg.frames_slots, cfg.frames_group
        )
    except Exception:
        log.exception("frame ring %s couldn't be made: no motion check", cfg.frames_path)
        ring = None
    params = Params(
        door_roi=cfg.motion_door_roi,
        ref_roi=cfg.motion_ref_roi,
        blur_ratio=cfg.motion_blur_ratio,
        travel_min=cfg.motion_travel_min,
        travel_lag_px=cfg.motion_travel_lag_px,
    )
    if ring is not None:
        blur = Blur(cfg.motion_ref_roi) if cfg.motion_ref_roi else None
        if blur is not None:
            ring.observers.append(blur.observe)
        controller.motion = Checker(ring, params, cfg.motion_gap_s, clock.monotonic, blur)
        log.info("frame ring %s: %d slots of %dx%d", ring.path, ring.slots, ring.width, ring.height)
    hw.camera.start_frames(ring, controller.frame_state)


def make_live(cfg: config.Config, hw, controller: Controller, loop: EventLoop, clock):
    """Live video, if configured (live_credentials_endpoint and iot_endpoint)."""
    if not cfg.live_enabled:
        log.info("live video off (no live_credentials_endpoint in the config)")
        return None
    from .live import LiveStream

    live = LiveStream(cfg, hw.camera, loop, clock)
    controller.status_extras["live"] = live.status
    log.info("live video on: channel %s in %s", cfg.live_channel, cfg.region)
    return live


def make_lan(cfg: config.Config, controller: Controller, loop: EventLoop, clock):
    """Home access (docs/lan.md), if configured: the allow-list, the audit
    queue, the shadow's lan section and the LAN socket's logic."""
    if not cfg.lan_enabled:
        log.info("home access off (no lan_socket in the config)")
        return None
    from .lan import AclStore, AuditQueue, LanControl, shadow_section

    directory = Path(cfg.lan_dir)
    acl = AclStore(directory, clock, cfg.lan_acl_max_age_s, cfg.lan_group)
    queue = AuditQueue(directory / "audit.jsonl", clock, cfg.lan_audit_max)
    loop.call_every(600.0, acl.save_age)

    def section() -> dict:
        return shadow_section(Path(cfg.lan_identity), acl, queue)

    control = LanControl(controller, acl, queue, clock)
    controller.status_extras["lan"] = section
    return acl, queue, section, control


def start_lan_socket(cfg: config.Config, control, link):
    """The LAN socket, once the cloud link exists (for its state and the
    audit upload). A failure here leaves the rest of garaged running."""
    if link is not None:
        control.cloud_connected = lambda: link.connected
        control.on_audit = link.flush_audit
    try:
        from .lan import LanServer

        server = LanServer(cfg.lan_socket, control, cfg.lan_group)
        server.start()
        return server
    except Exception:
        log.exception("lan: socket %s couldn't start; home access is off", cfg.lan_socket)
        return None


def start_cloud(
    cfg: config.Config, controller: Controller, loop: EventLoop, clock, live=None, lan=None
):
    """The AWS IoT link, if configured. A problem here (missing certificate,
    no paho-mqtt) is logged and the daemon carries on with local control."""
    if not cfg.iot_endpoint:
        log.info("cloud link off (no iot_endpoint in the config)")
        return None
    try:
        from .cloud import CloudLink

        link = CloudLink(cfg, controller, loop, clock, live=live, lan=lan)
        link.start()
        return link
    except Exception:
        log.exception("cloud link failed to start; running with local control only")
        return None


if __name__ == "__main__":
    sys.exit(main())
