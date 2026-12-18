"""Health readings from /sys and /proc (faked in a temp directory)."""

from __future__ import annotations

from garaged.clock import FakeClock
from garaged.health import DAY_S, Health


def _files(root, temp="41234\n", wireless=None, carrier="2\n", uptime="12345.67 999.0\n"):
    (root / "sys/class/thermal/thermal_zone0").mkdir(parents=True, exist_ok=True)
    (root / "sys/class/net/wlan0").mkdir(parents=True, exist_ok=True)
    (root / "proc/net").mkdir(parents=True, exist_ok=True)
    (root / "sys/class/thermal/thermal_zone0/temp").write_text(temp)
    (root / "sys/class/net/wlan0/carrier_changes").write_text(carrier)
    (root / "proc/uptime").write_text(uptime)
    (root / "proc/net/wireless").write_text(
        wireless
        or "Inter-| sta-|   Quality        |   Discarded packets\n"
        " face | tus | link level noise |  nwid  crypt   frag  retry   misc | beacon | 22\n"
        " wlan0: 0000   65.  -45.  -256        0      0      0      0      0        0\n"
    )


def test_reads_temperature_signal_and_uptime(tmp_path):
    _files(tmp_path)
    h = Health(FakeClock(), root=str(tmp_path)).sample()
    assert h == {
        "cpu_c": 41.2,
        "wifi_dbm": -45,
        "wifi_drops_24h": 0,
        "wifi_drops": 0,
        "uptime_s": 12345,
    }


def test_counts_wifi_drops_and_forgets_them_after_a_day(tmp_path):
    _files(tmp_path)
    clock = FakeClock()
    h = Health(clock, root=str(tmp_path))
    h.sample()  # baseline
    (tmp_path / "sys/class/net/wlan0/carrier_changes").write_text("6\n")  # two down/up pairs
    assert h.sample()["wifi_drops_24h"] == 2
    clock.sleep(DAY_S + 1)
    s = h.sample()
    assert (s["wifi_drops_24h"], s["wifi_drops"]) == (0, 2)


def test_missing_files_are_left_out(tmp_path):
    assert Health(FakeClock(), root=str(tmp_path)).sample() == {}


def test_no_wifi_line_means_no_signal(tmp_path):
    _files(tmp_path, wireless="Inter-|\n face |\n")
    assert "wifi_dbm" not in Health(FakeClock(), root=str(tmp_path)).sample()
