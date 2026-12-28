"""Reading JSON that something else wrote: the cloud, or another process here.

An exception that gets past a parser on the loop thread ends the daemon
(loop.py), so everything here has one way to fail, ValueError (or OSError for
a file). json.loads alone has more: RecursionError for deep nesting, and it
returns whole numbers too big for float(), which then raise OverflowError
wherever they are first used.
"""

from __future__ import annotations

import json
import math
import os
import stat
from pathlib import Path
from typing import Any


def loads(data: bytes | str) -> Any:
    """json.loads, but only ValueError for anything it can't read."""
    try:
        return json.loads(data)
    except RecursionError:
        raise ValueError("nested too deep") from None


def number(value: Any) -> float | None:
    """value as a finite float, or None if it isn't a number (true isn't)."""
    if isinstance(value, bool) or not isinstance(value, int | float):
        return None
    try:
        value = float(value)
    except OverflowError:  # a whole number past 1.8e308
        return None
    return value if math.isfinite(value) else None


def read_json(path: Path, limit: int) -> dict:
    """A JSON object from a regular file of at most `limit` bytes. No
    symlinks, and a named pipe can't hold up the loop: garaged reads files
    another user wrote. Raises OSError or ValueError, nothing else."""
    fd = os.open(path, os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0))
    with os.fdopen(fd, "rb") as f:
        st = os.fstat(f.fileno())
        if not stat.S_ISREG(st.st_mode) or st.st_size > limit:
            raise ValueError("not a regular file, or too big")
        doc = loads(f.read(limit + 1))
    if not isinstance(doc, dict):
        raise ValueError("not a JSON object")
    return doc
