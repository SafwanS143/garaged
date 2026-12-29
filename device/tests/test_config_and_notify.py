from __future__ import annotations

import os
import socket

import pytest

from garaged import config, sdnotify


def test_defaults_are_valid():
    cfg = config.load(None)
    assert cfg.pulse_s == 0.4
    assert cfg.travel_timeout_s == 18.5
    assert cfg.relay_pin == 17


def test_load_toml(tmp_path):
    p = tmp_path / "garaged.toml"
    p.write_text('hardware = "real"\npulse_s = 0.3\ntravel_timeout_s = 20\n')
    cfg = config.load(p)
    assert (cfg.hardware, cfg.pulse_s, cfg.travel_timeout_s) == ("real", 0.3, 20.0)


def test_overrides_win_over_the_file(tmp_path):
    p = tmp_path / "garaged.toml"
    p.write_text('hardware = "real"\n')
    assert config.load(p, hardware="fake").hardware == "fake"
    assert config.load(p, hardware=None).hardware == "real"


def test_unknown_key_is_an_error(tmp_path):
    p = tmp_path / "garaged.toml"
    p.write_text("puls_s = 0.4\n")
    with pytest.raises(ValueError, match="puls_s"):
        config.load(p)


def test_wrong_type_is_an_error(tmp_path):
    p = tmp_path / "garaged.toml"
    p.write_text('pulse_s = "long"\n')
    with pytest.raises(ValueError, match="pulse_s"):
        config.load(p)


@pytest.mark.parametrize("pulse", [0.0, 0.6, 5.0])
def test_pulse_out_of_range_is_rejected(tmp_path, pulse):
    p = tmp_path / "garaged.toml"
    p.write_text(f"pulse_s = {pulse}\n")
    with pytest.raises(ValueError):
        config.load(p)


def test_shipped_pi_config_loads():
    here = os.path.dirname(__file__)
    cfg = config.load(config.Path(here, "..", "pi", "garaged.toml"))
    assert cfg.hardware == "fake"  # the Pi's own config says real


def test_notify_without_systemd_does_nothing(monkeypatch):
    monkeypatch.delenv("NOTIFY_SOCKET", raising=False)
    assert sdnotify.notify("READY=1") is False


@pytest.mark.skipif(not hasattr(socket, "AF_UNIX"), reason="no Unix sockets")
def test_notify_sends_a_datagram(monkeypatch, tmp_path):
    path = str(tmp_path / "notify")
    with socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM) as sock:
        sock.bind(path)
        monkeypatch.setenv("NOTIFY_SOCKET", path)
        assert sdnotify.notify("READY=1") is True
        assert sock.recv(100) == b"READY=1"


def test_watchdog_interval_is_half_of_watchdogsec(monkeypatch):
    monkeypatch.setenv("WATCHDOG_USEC", "10000000")
    monkeypatch.setenv("WATCHDOG_PID", str(os.getpid()))
    assert sdnotify.watchdog_interval() == 5.0
    monkeypatch.setenv("WATCHDOG_PID", "1")  # meant for another process
    assert sdnotify.watchdog_interval() is None
    monkeypatch.delenv("WATCHDOG_USEC")
    assert sdnotify.watchdog_interval() is None


@pytest.mark.parametrize(
    "bad",
    [
        {"snapshot_width": 5000},
        {"snapshot_height": 10},
        {"camera_tuning": "/etc/x.json"},
        {"camera_rotation": 90},
    ],
)
def test_camera_settings_are_checked(bad):
    with pytest.raises(ValueError):
        config.Config(**bad)


def test_camera_tuning_by_name():
    cfg = config.load(None, camera_tuning="ov5647_noir.json")
    assert cfg.camera_tuning == "ov5647_noir.json"
    assert (cfg.snapshot_width, cfg.snapshot_height) == (1296, 972)


def test_find_tuning_file(tmp_path):
    from garaged.real import find_tuning_file

    local, system = tmp_path / "local", tmp_path / "system"
    (system / "pisp").mkdir(parents=True)
    (system / "pisp" / "ov5647_noir.json").write_text("{}")
    dirs = (str(local), str(system))
    found = find_tuning_file("ov5647_noir.json", "pisp", dirs)
    assert found == str(system / "pisp" / "ov5647_noir.json")
    with pytest.raises(RuntimeError, match="ov5647_noir.json not found"):
        find_tuning_file("ov5647_noir.json", "vc4", dirs)
