"""A small single-threaded event loop.

Everything that touches the door state or the relay runs on this one thread,
so two things can never press the relay at the same time. Other threads (GPIO
edge callbacks, the control socket) hand work over with `post` or `submit`.

With a FakeClock, tests drive it with `advance`, which runs every timer that
falls due in order, without real waiting.
"""

from __future__ import annotations

import heapq
import itertools
import queue
import threading
from collections.abc import Callable
from concurrent.futures import Future
from typing import Any

from .clock import Clock, FakeClock


class FatalError(RuntimeError):
    """The daemon must not carry on (a relay that won't let go). Whoever asked
    gets it, and it ends the loop too, even through submit()."""


class Handle:
    __slots__ = ("when", "fn", "cancelled")

    def __init__(self, when: float, fn: Callable[[], None]) -> None:
        self.when = when
        self.fn = fn
        self.cancelled = False

    def cancel(self) -> None:
        self.cancelled = True


class EventLoop:
    def __init__(self, clock: Clock) -> None:
        self.clock = clock
        self._timers: list[tuple[float, int, Handle]] = []
        self._seq = itertools.count()
        # SimpleQueue.put is safe to call from a signal handler.
        self._queue: queue.SimpleQueue[Callable[[], None]] = queue.SimpleQueue()
        self._stopping = threading.Event()

    # -- scheduling (call these from the loop thread only) --------------------

    def call_at(self, when: float, fn: Callable[[], None]) -> Handle:
        handle = Handle(when, fn)
        self._push(handle)
        return handle

    def call_later(self, delay: float, fn: Callable[[], None]) -> Handle:
        return self.call_at(self.clock.monotonic() + delay, fn)

    def call_every(self, interval: float, fn: Callable[[], None]) -> Handle:
        """Run `fn` every `interval` seconds until the handle is cancelled."""
        handle = Handle(self.clock.monotonic() + interval, lambda: None)

        def run() -> None:
            fn()
            if not handle.cancelled:
                # Keep a steady rhythm, but don't try to catch up after a stall.
                handle.when = max(handle.when + interval, self.clock.monotonic())
                self._push(handle)

        handle.fn = run
        self._push(handle)
        return handle

    def _push(self, handle: Handle) -> None:
        heapq.heappush(self._timers, (handle.when, next(self._seq), handle))

    # -- handing work over from other threads ----------------------------------

    def post(self, fn: Callable[[], None]) -> None:
        """Run `fn` on the loop thread soon. Safe from any thread."""
        self._queue.put(fn)

    def submit(self, fn: Callable[[], Any]) -> Future[Any]:
        """Run `fn` on the loop thread and return a Future with its result.
        An ordinary error goes to the caller and the loop carries on; a
        FatalError (or anything that isn't an Exception) also ends the loop."""
        future: Future[Any] = Future()

        def run() -> None:
            if not future.set_running_or_notify_cancel():
                return
            try:
                future.set_result(fn())
            except BaseException as exc:
                future.set_exception(exc)
                if isinstance(exc, FatalError) or not isinstance(exc, Exception):
                    raise

        self.post(run)
        return future

    # -- running ---------------------------------------------------------------

    def stop(self) -> None:
        """Ask run_forever to return. Safe from any thread or a signal handler."""
        self._stopping.set()
        self._queue.put(lambda: None)  # wake the loop

    def run_forever(self) -> None:
        """Run until stop(). An exception from a timer or posted callable ends
        the loop (and the daemon): systemd restarts it and the state is read
        fresh from the reed switches, which is safer than carrying on in an
        unknown state."""
        self._stopping.clear()
        while not self._stopping.is_set():
            self._drain()
            self._run_due(self.clock.monotonic())
            timeout = 0.5
            if self._timers:
                timeout = min(timeout, max(0.0, self._timers[0][0] - self.clock.monotonic()))
            try:
                fn = self._queue.get(timeout=timeout)
            except queue.Empty:
                continue
            fn()

    def _drain(self) -> None:
        while True:
            try:
                fn = self._queue.get_nowait()
            except queue.Empty:
                return
            fn()

    def _run_due(self, now: float) -> None:
        while self._timers and self._timers[0][0] <= now:
            _, _, handle = heapq.heappop(self._timers)
            if not handle.cancelled:
                handle.fn()
            self._drain()

    # -- tests -----------------------------------------------------------------

    def advance(self, seconds: float) -> None:
        """FakeClock only: move time forward by `seconds`, running everything
        that falls due on the way, in order."""
        clock = self.clock
        if not isinstance(clock, FakeClock):
            raise TypeError("advance() needs a FakeClock")
        target = clock.monotonic() + seconds
        self._drain()
        while self._timers and self._timers[0][0] <= target:
            when, _, handle = heapq.heappop(self._timers)
            if handle.cancelled:
                continue
            clock.set(when)
            handle.fn()
            self._drain()
        clock.set(target)
        self._drain()
