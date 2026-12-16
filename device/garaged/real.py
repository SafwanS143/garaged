"""Real hardware: relay and reeds on GPIO (gpiozero + lgpio), camera via picamera2.

gpiozero and picamera2 come from apt on the Pi (python3-gpiozero, python3-lgpio,
python3-picamera2); they are imported here only, so the rest of the daemon and
the tests run anywhere.
"""

from __future__ import annotations

import logging
import os
import threading
import time
from collections.abc import Callable
from contextlib import ExitStack
from pathlib import Path

from .config import Config
from .hardware import FrameSink, Hardware, StreamSettings

log = logging.getLogger("garaged.hw")

# Where libcamera's Raspberry Pi tuning files live, per ISP ("pisp" on a Pi 5,
# "vc4" before it). The same places picamera2's load_tuning_file searches.
TUNING_DIRS = ("/usr/local/share/libcamera/ipa/rpi", "/usr/share/libcamera/ipa/rpi")


class GpioRelay:
    def __init__(self, pin: int) -> None:
        from gpiozero import DigitalOutputDevice

        # DFR0473 is active-high: pin high = contacts closed = button pressed.
        # initial_value=False keeps it low, as config.txt already set it at boot.
        self._dev = DigitalOutputDevice(pin, active_high=True, initial_value=False)

    def on(self) -> None:
        self._dev.on()

    def off(self) -> None:
        self._dev.off()

    @property
    def is_on(self) -> bool:
        return bool(self._dev.value)

    def close(self) -> None:
        self._dev.off()
        self._dev.close()


class GpioReed:
    def __init__(self, pin: int) -> None:
        from gpiozero import DigitalInputDevice

        # Switch between the pin and GND with the internal pull-up: magnet near
        # = contact closed = pin low = active. No bounce_time: the daemon
        # debounces both reeds together.
        self._dev = DigitalInputDevice(pin, pull_up=True, bounce_time=None)

    @property
    def is_active(self) -> bool:
        return bool(self._dev.is_active)

    def on_change(self, callback: Callable[[], None]) -> None:
        self._dev.when_activated = lambda: callback()
        self._dev.when_deactivated = lambda: callback()

    def close(self) -> None:
        self._dev.close()


class PiCamera:
    """Opens the camera per snapshot, so a missing or broken camera never stops
    the daemon from starting; snapshots just fail with an error.

    For live video the camera stays open in video mode: the lores stream
    (e.g. 960x720 YUV) goes to the H.264 encoder and the main stream (the
    snapshot size) is there for snapshots taken while streaming. One lock
    covers both, so a snapshot and a stream start never fight over the
    camera."""

    def __init__(self, size: tuple[int, int], tuning: str = "", rotation: int = 0) -> None:
        self.size = size
        self.tuning = tuning
        self.rotation = rotation
        self._lock = threading.Lock()
        self._stream = None  # (Picamera2, encoder) while streaming
        # picamera2 (and numpy under it) takes a second or two to import on
        # the Pi; do it now in the background so the first snapshot is quicker.
        threading.Thread(target=_import_picamera2, name="picamera2-import", daemon=True).start()

    def capture(self, path: Path) -> None:
        with self._lock:
            if self._stream is not None:
                # Already running and exposed: take the frame now, no settling.
                self._stream[0].capture_file(str(path), name="main")
                return
            cam = self._open()
            try:
                config = cam.create_still_configuration(
                    main={"size": self.size}, transform=self._transform()
                )
                cam.configure(config)
                cam.start()
                # Let auto-exposure settle before the frame is taken. (Not
                # start_and_capture_file: it switches to picamera2's own default
                # still mode, full sensor size, ignoring the configure above.)
                time.sleep(1)
                cam.capture_file(str(path))
                cam.stop()
            finally:
                cam.close()

    def start_stream(self, sink: FrameSink, settings: StreamSettings) -> None:
        with self._lock:
            if self._stream is not None:
                raise RuntimeError("already streaming")
            cam = self._open()
            try:
                config = cam.create_video_configuration(
                    main={"size": self.size, "format": "RGB888"},
                    lores={"size": (settings.width, settings.height), "format": "YUV420"},
                    encode="lores",
                    buffer_count=4,
                    transform=self._transform(),
                    # Frame time between 1/fps and 1/min_fps: in the dark,
                    # auto-exposure may slow the frame rate to expose longer.
                    controls={
                        "FrameDurationLimits": (
                            1_000_000 // settings.fps,
                            1_000_000 // settings.min_fps,
                        )
                    },
                )
                cam.configure(config)
                encoder = _make_encoder(settings)
                cam.start_recording(encoder, _make_output(sink), name="lores")
            except BaseException:
                cam.close()
                raise
            self._stream = (cam, encoder)

    def stop_stream(self) -> None:
        with self._lock:
            if self._stream is None:
                return
            cam, _ = self._stream
            self._stream = None
            try:
                cam.stop_recording()
            finally:
                cam.close()

    def force_key_frame(self) -> None:
        stream = self._stream  # no lock: picamera2 only bumps a counter
        if stream is not None:
            stream[1].force_key_frame()

    def _transform(self):
        from libcamera import Transform

        # 180 degrees is a flip both ways, done by the sensor itself.
        flip = int(self.rotation == 180)
        return Transform(hflip=flip, vflip=flip)

    def _open(self):
        """Open the camera with the right tuning file. Caller holds the lock."""
        from picamera2 import Picamera2

        # Point libcamera at the tuning file *before* anything starts it. The
        # check just below starts libcamera, and libcamera reads this variable
        # once, when it starts. Give a real path, not picamera2's tuning dict:
        # for a dict, picamera2 writes a temp file, sets the variable to it,
        # deletes the file once the camera is open and leaves the variable set,
        # so the next snapshot's check found a deleted file and saw no camera.
        tuning = None
        if self.tuning:
            platform = "vc4" if Picamera2.platform.name == "VC4" else "pisp"
            tuning = find_tuning_file(self.tuning, platform)
            os.environ["LIBCAMERA_RPI_TUNING_FILE"] = tuning
        else:
            os.environ.pop("LIBCAMERA_RPI_TUNING_FILE", None)
        if not Picamera2.global_camera_info():
            raise RuntimeError("no camera found; check the ribbon cable is seated at both ends")
        return Picamera2(tuning=tuning)


def _make_encoder(settings: StreamSettings):
    """picamera2's libx264 encoder (the Pi 5 has no hardware H.264), tuned for
    live viewing rather than recording."""
    import time as _time

    import av
    from picamera2.encoders import LibavH264Encoder
    from picamera2.request import MappedArray

    key_type = av.video.frame.PictureType.I

    class LiveH264Encoder(LibavH264Encoder):
        def _encode(self, stream, request) -> None:
            # picamera2 0.3.39's own _encode, with one fix: it forces a
            # keyframe with frame.pict_type = "I", which PyAV 14 (trixie)
            # rejects ("an integer is required"), killing the camera thread.
            # Several requests in a row also make just one keyframe here.
            request.acquire()
            self._request_release_queue.append(request)
            timestamp_us = self._timestamp(request)
            with MappedArray(request, stream) as m:
                frame = av.VideoFrame.from_numpy_buffer(
                    m.array, format=self._av_input_format, width=self.width
                )
                frame.pts = timestamp_us
                if self._key_frames_requested > self._key_frames_generated:
                    self._key_frames_generated = self._key_frames_requested
                    frame.pict_type = key_type
                for packet in self._stream.encode(frame):
                    self._lasttimestamp = (_time.monotonic_ns(), packet.pts)
                    self.outputframe(
                        bytes(packet), packet.is_keyframe, timestamp=packet.pts, packet=packet
                    )
            while len(self._request_release_queue) > self._request_release_delay:
                self._request_release_queue.popleft().release()

        def _start(self) -> None:
            super()._start()
            ctx = self._stream.codec_context
            # picamera2 asks for frame threads, and each one holds a frame
            # back: about 6 frames (400 ms) of delay on a Pi 5. Slice
            # threads split each frame instead and add no delay.
            ctx.thread_type = av.codec.context.ThreadType.SLICE
            ctx.thread_count = 2
            # Cap the bitrate over ~1 s so a keyframe or a sudden change
            # (the door moving) doesn't burst past what cellular can take.
            ctx.options["maxrate"] = str(settings.bitrate)
            ctx.options["bufsize"] = str(settings.bitrate)

    # ultrafast + zerolatency (picamera2's defaults) give constrained
    # baseline, which every phone browser decodes in hardware.
    return LiveH264Encoder(
        bitrate=settings.bitrate,
        iperiod=settings.keyframe_every,
        framerate=settings.fps,
    )


def _make_output(sink: FrameSink):
    from picamera2.outputs import Output

    class SinkOutput(Output):
        def outputframe(self, frame, keyframe=True, timestamp=None, packet=None, audio=False):
            if not audio:
                sink(bytes(frame), bool(keyframe), int(timestamp or 0))

    return SinkOutput()


def find_tuning_file(name: str, platform: str, dirs: tuple[str, ...] = TUNING_DIRS) -> str:
    """Full path of a libcamera tuning file such as ov5647_noir.json."""
    for base in dirs:
        path = os.path.join(base, platform, name)
        if os.path.isfile(path):
            return path
    raise RuntimeError(f"camera tuning file {name} not found in {', '.join(dirs)} ({platform})")


def _import_picamera2() -> None:
    try:
        import picamera2  # noqa: F401
    except Exception as exc:
        log.warning("picamera2 not available, snapshots will fail: %s", exc)


def build(cfg: Config) -> Hardware:
    with ExitStack() as stack:
        relay = GpioRelay(cfg.relay_pin)
        stack.callback(relay.close)
        closed_reed = GpioReed(cfg.closed_reed_pin)
        stack.callback(closed_reed.close)
        open_reed = GpioReed(cfg.open_reed_pin)
        stack.callback(open_reed.close)
        closers = stack.pop_all()  # everything opened: hand ownership to Hardware
    return Hardware(
        kind="real",
        relay=relay,
        closed_reed=closed_reed,
        open_reed=open_reed,
        camera=PiCamera(
            (cfg.snapshot_width, cfg.snapshot_height), cfg.camera_tuning, cfg.camera_rotation
        ),
        _closers=[closers.close],
    )
