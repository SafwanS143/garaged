from __future__ import annotations

import json

from garaged.clock import FakeClock
from garaged.wan import BOOT_GRACE_S, WanLog, default_gateway


def test_default_gateway_from_proc_net_route(tmp_path):
    route = tmp_path / "route"
    route.write_text(
        "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\n"
        "wlan0\t0000A8C0\t00000000\t0001\t0\t0\t600\t00FFFFFF\n"
        "wlan0\t00000000\t010CA8C0\t0003\t0\t0\t600\t00000000\n"
    )
    assert default_gateway(str(route)) == "192.168.12.1"
    assert default_gateway(str(tmp_path / "missing")) is None


def test_outage_survives_a_restart(tmp_path):
    clock = FakeClock()
    path = tmp_path / "wan.json"
    wan = WanLog(clock, path)
    wan.connected()
    wan.disconnected("keepalive timeout")
    clock.sleep(30)
    wan.record(True)
    clock.sleep(300)  # then garaged was restarted (Wi-Fi watchdog reboot)

    again = WanLog(clock, path)
    [rec] = again.queue
    assert rec["restarted"] is True
    assert rec["down_s"] == 30.0  # closed at the last sign of life
    assert rec["pings"] == 1
    again.connected()
    again.published(list(again.queue))
    assert json.loads(path.read_text())["queue"] == []


def test_slow_first_connect_counts_as_an_outage(tmp_path):
    clock = FakeClock()
    wan = WanLog(clock, None)
    clock.sleep(BOOT_GRACE_S + 60)
    [rec] = wan.connected()
    assert rec["reason"] == "no connection since garaged started"
    assert rec["down_s"] == BOOT_GRACE_S + 60


def test_quick_first_connect_is_not_an_outage(tmp_path):
    clock = FakeClock()
    wan = WanLog(clock, None)
    clock.sleep(5)
    assert wan.connected() == []
    wan.disconnected("x")
    wan.disconnected("y")  # still the same outage
    clock.sleep(10)
    [rec] = wan.connected()
    assert rec["reason"] == "x"


def test_wifi_drops_during_the_outage(tmp_path):
    clock = FakeClock()
    drops = iter([3, 5])
    wan = WanLog(clock, None, wifi_drops=lambda: next(drops))
    wan.connected()
    wan.disconnected("x")
    clock.sleep(10)
    [rec] = wan.connected()
    assert rec["wifi_drops"] == 2
