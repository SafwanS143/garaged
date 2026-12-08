#!/bin/bash
# Wi-Fi watchdog for the garage Pi. Run once a minute by wifi-watchdog.timer.
#
# Pings the default gateway. If it has been unreachable for:
#   3 min  -> turn the Wi-Fi radio off and on, then bring the profile back up
#   10 min -> reboot (at most once per hour, so a router outage doesn't
#             reboot-loop the Pi all night)
# Every action is logged to the journal: journalctl -t wifi-watchdog
set -u

STATE_DIR=/run/wifi-watchdog        # cleared on boot
PERSIST_DIR=/var/lib/wifi-watchdog  # survives reboots
CYCLE_AFTER_S=${CYCLE_AFTER_S:-180}
REBOOT_AFTER_S=${REBOOT_AFTER_S:-600}
REBOOT_MIN_GAP_S=${REBOOT_MIN_GAP_S:-3600}

mkdir -p "$STATE_DIR" "$PERSIST_DIR"
log() { logger -t wifi-watchdog -- "$*"; }
now=$(date +%s)

gateway=$(ip -4 route show default 2>/dev/null | awk '/default/ {print $3; exit}')
if [ -z "$gateway" ] && [ -f "$STATE_DIR/gateway" ]; then
    gateway=$(cat "$STATE_DIR/gateway")
fi

if [ -n "$gateway" ] && ping -c 3 -W 2 -q "$gateway" >/dev/null 2>&1; then
    echo "$gateway" > "$STATE_DIR/gateway"
    if [ -f "$STATE_DIR/fail_since" ]; then
        log "gateway $gateway reachable again after $(( now - $(cat "$STATE_DIR/fail_since") ))s"
        rm -f "$STATE_DIR/fail_since" "$STATE_DIR/cycled"
    fi
    exit 0
fi

if [ ! -f "$STATE_DIR/fail_since" ]; then
    echo "$now" > "$STATE_DIR/fail_since"
    log "gateway ${gateway:-<no default route>} unreachable"
    exit 0
fi
down_s=$(( now - $(cat "$STATE_DIR/fail_since") ))

if [ "$down_s" -ge "$REBOOT_AFTER_S" ]; then
    last=$(cat "$PERSIST_DIR/last_reboot" 2>/dev/null || echo 0)
    if [ $(( now - last )) -ge "$REBOOT_MIN_GAP_S" ]; then
        log "gateway unreachable for ${down_s}s, rebooting"
        echo "$now" > "$PERSIST_DIR/last_reboot"
        sync
        systemctl reboot
    else
        log "gateway unreachable for ${down_s}s; last watchdog reboot was $(( now - last ))s ago, not rebooting again yet"
    fi
    exit 0
fi

if [ "$down_s" -ge "$CYCLE_AFTER_S" ] && [ ! -f "$STATE_DIR/cycled" ]; then
    log "gateway unreachable for ${down_s}s, cycling the Wi-Fi radio"
    touch "$STATE_DIR/cycled"
    nmcli radio wifi off
    sleep 3
    nmcli radio wifi on
    sleep 5
    # A failed handshake makes NetworkManager block autoconnect while it waits
    # for a password nobody will type; bringing the profile up explicitly clears that.
    profile=$(nmcli -t -f NAME,TYPE connection show | awk -F: '$2=="802-11-wireless" {print $1; exit}')
    if [ -n "$profile" ]; then
        if nmcli connection up "$profile" >/dev/null 2>&1; then
            log "reconnected '$profile'"
        else
            log "could not bring '$profile' up yet; NetworkManager keeps retrying"
        fi
    fi
fi
