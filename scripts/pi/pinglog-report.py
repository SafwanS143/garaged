#!/usr/bin/env python3
"""Summarise the overnight ping log written by pinglog.sh.

Prints the window covered, lost pings, the longest gap between replies, RTT
percentiles and the signal range, then any Wi-Fi drops or watchdog actions
from the journal in the same window.

On the Pi:        python3 pinglog-report.py [/var/log/pinglog.csv]
From the laptop:  ssh garage python3 - < scripts/pi/pinglog-report.py
"""

import csv
import subprocess
import sys
from datetime import datetime

path = sys.argv[1] if len(sys.argv) > 1 else "/var/log/pinglog.csv"
with open(path, newline="") as f:
    rows = list(csv.DictReader(f))
if not rows:
    sys.exit("no data")


def ts(row):
    return datetime.strptime(row["time"], "%Y-%m-%dT%H:%M:%SZ")


rtts = sorted(float(r["rtt_ms"]) for r in rows if r["rtt_ms"] != "LOST")
signals = [int(r["signal_dbm"]) for r in rows if r["signal_dbm"]]
lost = sum(r["rtt_ms"] == "LOST" for r in rows)

longest_gap = 0.0
outages = 0
last_ok = None
in_outage = False
for r in rows:
    if r["rtt_ms"] == "LOST":
        in_outage = True
        continue
    if last_ok is not None:
        longest_gap = max(longest_gap, (ts(r) - last_ok).total_seconds())
    if in_outage:
        outages += 1
        in_outage = False
    last_ok = ts(r)
if in_outage:
    outages += 1


def pct(p):
    return rtts[min(len(rtts) - 1, int(len(rtts) * p))]


hours = (ts(rows[-1]) - ts(rows[0])).total_seconds() / 3600
print(f"window      {hours:.1f} h ({len(rows)} pings)")
print(f"lost        {lost} ({100 * lost / len(rows):.2f}%), {outages} outage(s)")
print(f"longest gap between replies {longest_gap:.0f} s (10 s is normal)")
if rtts:
    print(
        f"rtt ms      p50 {pct(0.5):.1f}  p95 {pct(0.95):.1f}  p99 {pct(0.99):.1f}  max {rtts[-1]:.1f}"
    )
temps = [float(r["cpu_c"]) for r in rows if r.get("cpu_c")]
if temps:
    print(f"cpu temp C  min {min(temps):.1f}  max {max(temps):.1f}")
if signals:
    print(
        f"signal dBm  worst {min(signals)}  best {max(signals)}  (-67 or better is good)"
    )

since = rows[0]["time"].replace("T", " ").rstrip("Z") + " UTC"
print(f"--- Wi-Fi drops and watchdog actions since {since}")
out = subprocess.run(
    [
        "journalctl",
        "--since",
        since,
        "--no-pager",
        "-o",
        "short-iso",
        "-u",
        "NetworkManager",
        "-t",
        "wifi-watchdog",
    ],
    capture_output=True,
    check=False,  # journalctl exits non-zero when nothing matches
    text=True,
).stdout
events = [
    line
    for line in out.splitlines()
    if "wifi-watchdog" in line
    or (
        "wlan0" in line
        and ("-> disconnected" in line or "-> failed" in line or "-> activated" in line)
    )
]
print("\n".join(events) if events else "none")
