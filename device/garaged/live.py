"""Live video, on demand.

Nothing streams until someone opens live view in the app. Then:

1. The API Lambda sends `{"action": "start"}` on `<prefix>/live` (one per
   tap), and the app sends `{"action": "renew"}` every ~25 s while live view
   is on screen.
2. garaged starts the camera in video mode (picamera2 + libx264; the Pi 5 has
   no hardware encoder) and the `garaged-live` helper, a small Go program that
   is the master of the door's Kinesis Video Streams signalling channel. It
   answers the phone's WebRTC offer and sends it the frames garaged pipes to
   its stdin (see device/live/internal/stream/frames.go for the format).
3. It stops on the first of:
   - live_idle_s (60 s) without a start or renew: the app was closed;
   - live_linger_s (20 s) after the last viewer disconnected;
   - live_max_s (10 min) after the last *tap*: renewals alone can't keep it
     going forever, so a phone left open on a counter doesn't stream all
     day. A new tap starts a new 10 minutes.

State lives on the event loop thread. Starting and stopping (camera, helper
process: a second or two each) run on their own thread and post back, so
they never delay a door command. They take turns (_work_lock), and a start
that was called off before its thread got going does nothing: a stop that
overtook it would otherwise leave a stream nobody stops.
"""

from __future__ import annotations

import functools
import json
import logging
import os
import struct
import subprocess
import threading
from collections.abc import Callable
from pathlib import Path
from typing import IO, Any, Protocol

from .clock import Clock
from .config import Config
from .hardware import Camera, StreamSettings
from .loop import EventLoop, Handle

log = logging.getLogger("garaged.live")

HEADER = struct.Struct(">IQB")  # frame length, timestamp (us), flags (bit 0 = keyframe)

# No frame for this long while streaming: the camera or encoder has died.
STALL_S = 6.0
# A helper that hasn't taken a frame for this long when we want to stop is hung.
PIPE_STUCK_S = 1.0
# At shutdown, wait this long for a start under way (systemd allows 5 s in all).
CLOSE_WAIT_S = 2.0

OFF, STARTING, ON, STOPPING = "off", "starting", "on", "stopping"


class Process(Protocol):
    """The part of subprocess.Popen used here (faked in the tests)."""

    stdin: IO[bytes] | None
    stdout: IO[bytes] | None

    def wait(self, timeout: float | None = None) -> int: ...
    def terminate(self) -> None: ...
    def kill(self) -> None: ...
    def poll(self) -> int | None: ...


def spawn_helper(args: list[str]) -> Process:
    # stderr is inherited: the helper's log lines land in garaged's journal.
    return subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, bufsize=0)


def _start_thread(fn: Callable[[], None]) -> None:
    threading.Thread(target=fn, name="garaged-live", daemon=True).start()


class LiveStream:
    def __init__(
        self,
        cfg: Config,
        camera: Camera,
        loop: EventLoop,
        clock: Clock,
        spawn: Callable[[list[str]], Process] = spawn_helper,
        run_in_thread: Callable[[Callable[[], None]], None] = _start_thread,
    ) -> None:
        self.cfg = cfg
        self.camera = camera
        self.loop = loop
        self.clock = clock
        self._spawn = spawn
        self._run_in_thread = run_in_thread
        self.settings = StreamSettings(
            width=cfg.live_width,
            height=cfg.live_height,
            fps=cfg.live_fps,
            min_fps=cfg.live_min_fps,
            bitrate=cfg.live_bitrate_kbps * 1000,
        )

        # Loop-thread state.
        self.state = OFF
        self.viewers = 0
        self.sessions = 0
        self.last_error = ""
        self.last_source = ""
        self.last_stop = ""
        self._idle_at = 0.0  # monotonic: stop when reached
        self._cap_at = 0.0  # monotonic: the 10-minute limit since the last tap
        self._deadline: Handle | None = None
        self._linger: Handle | None = None
        self._had_viewer = False
        self._restart = False  # a tap came while stopping: start again after
        self._started_at = 0.0  # monotonic, for the log
        self._generation = 0  # which session a posted event belongs to
        self._watch: Handle | None = None
        self._frames_at_check = 0

        # Shared with the encoder thread.
        self._work_lock = threading.Lock()
        self._called_off = 0  # the newest session told to stop (set on the loop thread)
        self._proc: Process | None = None
        self._pipe_lock = threading.Lock()
        self._pipe_broken = False
        self.frames_sent = 0

    # -- requests (loop thread) --------------------------------------------------------

    def request(self, fresh: bool, source: str = "") -> tuple[bool, str, str]:
        """A tap (fresh) or a renewal from the app. Returns (ok, code, message)."""
        now = self.clock.monotonic()
        if not fresh and self.state in (OFF, STOPPING) and not self._restart:
            # Renewals only keep a stream going; after a stop, it takes a tap.
            return False, "stopped", "live view has stopped; tap to watch again"
        if fresh:
            self._cap_at = now + self.cfg.live_max_s
            self.last_source = source
        self._idle_at = min(now + self.cfg.live_idle_s, self._cap_at)
        if self.state == OFF:
            self._start()
        elif self.state == STOPPING:
            self._restart = True
        self._arm()
        if self.state == ON:
            return True, "streaming", "live video is on"
        return True, "starting", "starting live video"

    def stop(self, reason: str = "asked") -> None:
        """Stop now (garagectl live stop, or daemon shutdown)."""
        self._restart = False
        if self.state in (STARTING, ON):
            self._stop(reason)

    def status(self) -> dict:
        now = self.clock.monotonic()
        on = self.state in (STARTING, ON)
        return {
            "state": self.state,
            "viewers": self.viewers,
            "ends_in": round(max(0.0, self._idle_at - now)) if on else None,
            "sessions": self.sessions,
            "frames": self.frames_sent,
            "last_source": self.last_source or None,
            "last_stop": self.last_stop or None,
            "last_error": self.last_error or None,
        }

    def close(self) -> None:
        """Daemon shutdown: stop synchronously (camera released, helper gone)."""
        self._cancel_timers()
        self._restart = False
        if self.state != OFF:
            self.state = STOPPING
            self._called_off = self._generation
            waited = self._work_lock.acquire(timeout=CLOSE_WAIT_S)
            try:
                self._stop_work()
            finally:
                if waited:
                    self._work_lock.release()
            self.state = OFF

    # -- lifecycle (loop thread) -------------------------------------------------------

    def _arm(self) -> None:
        if self._deadline is not None:
            self._deadline.cancel()
        delay = max(0.0, self._idle_at - self.clock.monotonic())
        self._deadline = self.loop.call_later(delay, self._deadline_reached)

    def _deadline_reached(self) -> None:
        self._deadline = None
        if self.state not in (STARTING, ON):
            return
        now = self.clock.monotonic()
        if now < self._idle_at:
            self._arm()
            return
        self._stop("10-minute limit" if now >= self._cap_at else "app stopped asking")

    def _start(self) -> None:
        self.state = STARTING
        self.viewers = 0
        self._had_viewer = False
        self._generation += 1
        self.sessions += 1
        self._started_at = self.clock.monotonic()
        gen = self._generation
        log.info("live: starting (asked by %s)", self.last_source or "?")
        self._run_in_thread(lambda: self._start_work(gen))

    def _stop(self, reason: str) -> None:
        self._cancel_timers()
        self.state = STOPPING
        self.last_stop = reason
        seconds = self.clock.monotonic() - self._started_at
        log.info("live: stopping after %.0f s (%s)", seconds, reason)
        gen = self._called_off = self._generation
        self._run_in_thread(lambda: self._stop_then_post(gen))

    def _cancel_timers(self) -> None:
        for h in (self._deadline, self._linger, self._watch):
            if h is not None:
                h.cancel()
        self._deadline = self._linger = self._watch = None

    def _check_frames(self) -> None:
        self._watch = None
        if self.state != ON:
            return
        if self.frames_sent == self._frames_at_check:
            self.last_error = f"no video frames for {STALL_S:g} s (camera or encoder stopped)"
            log.error("live: %s", self.last_error)
            self._stop("camera stalled")
            return
        self._frames_at_check = self.frames_sent
        self._watch = self.loop.call_later(STALL_S, self._check_frames)

    def _started(self, gen: int) -> None:
        if gen != self._generation or self.state != STARTING:
            return
        self.state = ON
        self.last_error = ""
        self._frames_at_check = self.frames_sent
        self._watch = self.loop.call_later(STALL_S, self._check_frames)
        log.info(
            "live: camera streaming %dx%d at %d-%d fps (%.1f s to start)",
            self.settings.width,
            self.settings.height,
            self.settings.min_fps,
            self.settings.fps,
            self.clock.monotonic() - self._started_at,
        )

    def _start_failed(self, gen: int, error: str) -> None:
        if gen != self._generation:
            return
        log.error("live: couldn't start: %s", error)
        self.last_error = error
        if self.state != STARTING:
            return  # already told to stop: _stopped finishes it (and a new tap)
        self.last_stop = "failed to start"
        self.state = OFF
        self._cancel_timers()
        self._restart = False

    def _stopped(self, gen: int) -> None:
        if gen != self._generation:
            return
        self.state = OFF
        self.viewers = 0
        if self._restart:
            self._restart = False
            if self._idle_at > self.clock.monotonic():
                self._start()
                self._arm()

    # -- events from the helper (loop thread) ------------------------------------------

    def _event(self, gen: int, ev: dict) -> None:
        if gen != self._generation or self.state not in (STARTING, ON):
            return
        kind = ev.get("event")
        if kind == "keyframe":
            self.camera.force_key_frame()
        elif kind == "ready":
            log.info(
                "live: helper connected to signalling (%.1f s after start)",
                self.clock.monotonic() - self._started_at,
            )
        elif kind == "peers":
            count = ev.get("count")
            if not isinstance(count, int) or count < 0:
                return
            if count != self.viewers:
                log.info("live: %d viewer(s)", count)
            self.viewers = count
            if count > 0:
                self._had_viewer = True
                if self._linger is not None:
                    self._linger.cancel()
                    self._linger = None
            elif self._had_viewer and self._linger is None:
                self._linger = self.loop.call_later(self.cfg.live_linger_s, self._lingered)

    def _lingered(self) -> None:
        self._linger = None
        if self.viewers == 0 and self.state in (STARTING, ON):
            self._stop("no one watching")

    def _helper_exited(self, gen: int, code: int | None) -> None:
        if gen != self._generation or self.state not in (STARTING, ON):
            return  # it was told to stop
        self.last_error = f"garaged-live exited (code {code})"
        log.error("live: %s", self.last_error)
        self._stop("helper exited")

    # -- worker threads ----------------------------------------------------------------

    def helper_args(self) -> list[str]:
        c = self.cfg
        return [
            c.live_helper,
            "-region",
            c.region,
            "-channel",
            c.live_channel,
            "-credentials-endpoint",
            c.live_credentials_endpoint,
            "-role-alias",
            c.live_role_alias,
            "-thing",
            c.thing_name,
            "-cert",
            c.iot_cert_file,
            "-key",
            c.iot_key_file,
            "-ca",
            c.iot_ca_file,
            # Next to the snapshots, in garaged's state directory on the Pi.
            "-cache",
            str(Path(c.snapshot_dir).parent / "live-channel.json"),
        ]

    def _start_work(self, gen: int) -> None:
        with self._work_lock:
            if gen > self._called_off:
                self._start_stream(gen)

    def _start_stream(self, gen: int) -> None:
        """Start the helper first (it connects to AWS while the camera warms
        up), then the camera. Every outcome is posted to the loop."""
        proc = None
        try:
            if not os.path.exists(self.cfg.live_helper):
                raise RuntimeError(f"{self.cfg.live_helper} is missing; run scripts/deploy.sh")
            proc = self._spawn(self.helper_args())
            with self._pipe_lock:
                self._proc = proc
                self._pipe_broken = False
            self._run_in_thread(functools.partial(self._read_events, gen, proc))
            self.camera.start_stream(self._write_frame, self.settings)
        except Exception as exc:
            err = str(exc) or type(exc).__name__
            log.exception("live: start failed")
            if proc is not None:
                self._end_helper(proc)
            self.loop.post(lambda: self._start_failed(gen, err[:200]))
            return
        self.loop.post(lambda: self._started(gen))

    def _stop_then_post(self, gen: int) -> None:
        with self._work_lock:
            self._stop_work()
        self.loop.post(lambda: self._stopped(gen))

    def _stop_work(self) -> None:
        self._free_encoder()
        try:
            self.camera.stop_stream()
        except Exception:
            log.exception("live: camera stop failed")
        with self._pipe_lock:
            proc, self._proc = self._proc, None
        if proc is not None:
            self._end_helper(proc)

    def _free_encoder(self) -> None:
        """The camera waits for its encoder thread when it stops, and that
        thread may be stuck writing to a helper that no longer reads. Killing
        the helper breaks the pipe and lets it go."""
        proc = self._proc
        self._pipe_broken = True  # no more frames
        if self._pipe_lock.acquire(timeout=PIPE_STUCK_S):
            self._pipe_lock.release()
        elif proc is not None:
            log.error("live: the helper stopped reading; killing it")
            proc.kill()

    def _end_helper(self, proc: Process) -> None:
        """Close its stdin (it exits on EOF), then insist."""
        try:
            if proc.stdin is not None:
                proc.stdin.close()
        except OSError:
            pass
        try:
            proc.wait(timeout=3)
        except subprocess.TimeoutExpired:
            proc.terminate()
            try:
                proc.wait(timeout=2)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()

    def _write_frame(self, data: bytes, key: bool, ts_us: int) -> None:
        """Encoder thread: one frame to the helper's stdin."""
        with self._pipe_lock:
            proc = self._proc
            if proc is None or proc.stdin is None or self._pipe_broken:
                return
            try:
                proc.stdin.write(HEADER.pack(len(data), ts_us & 0xFFFFFFFFFFFFFFFF, int(key)))
                proc.stdin.write(data)
                proc.stdin.flush()
                self.frames_sent += 1
            except (OSError, ValueError):
                # The helper died (its exit is reported by _read_events).
                self._pipe_broken = True

    def _read_events(self, gen: int, proc: Process) -> None:
        """Helper's stdout: one JSON object per line, until it exits."""
        assert proc.stdout is not None
        for line in iter(proc.stdout.readline, b""):
            ev = _parse_event(line)
            if ev is not None:
                self.loop.post(lambda ev=ev: self._event(gen, ev))
        code = proc.poll()
        if code is None:
            try:
                code = proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                code = None
        self.loop.post(lambda: self._helper_exited(gen, code))


def _parse_event(line: bytes) -> dict[str, Any] | None:
    try:
        ev = json.loads(line)
    except (UnicodeDecodeError, json.JSONDecodeError):
        return None
    return ev if isinstance(ev, dict) else None
