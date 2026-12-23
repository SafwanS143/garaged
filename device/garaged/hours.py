"""A daily window of local time, like "02:00-04:00"."""

from __future__ import annotations

import time
from dataclasses import dataclass


@dataclass(frozen=True)
class Hours:
    """Local times of day, "HH:MM-HH:MM"; past midnight is fine."""

    start: int  # minutes since midnight
    end: int

    @classmethod
    def parse(cls, text: str) -> Hours:
        try:
            parts = [part.split(":") for part in text.split("-")]
            (h0, m0), (h1, m1) = [(int(h), int(m)) for h, m in parts]
        except (ValueError, AttributeError):
            raise ValueError(f'hours must look like "02:00-04:00", not {text!r}') from None
        if not (0 <= h0 < 24 and 0 <= h1 < 24 and 0 <= m0 < 60 and 0 <= m1 < 60):
            raise ValueError(f"no such time of day in {text!r}")
        if (h0, m0) == (h1, m1):
            raise ValueError(f"the hours {text!r} start and end at the same time")
        return cls(h0 * 60 + m0, h1 * 60 + m1)

    def contain(self, lt: time.struct_time) -> bool:
        m = lt.tm_hour * 60 + lt.tm_min
        if self.start <= self.end:
            return self.start <= m < self.end
        return m >= self.start or m < self.end
