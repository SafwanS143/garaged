#!/bin/bash
# Session 5 bench check: reboot the Pi N times (default 20) and, after each
# boot, confirm the relay pin is output-low and garaged is running. Watch the
# relay's LED while it runs: it must never blip.
#
#   scripts/reboot-test.sh          # 20 reboots over home Wi-Fi (garage-lan)
#   N=5 GARAGE_HOST=garage scripts/reboot-test.sh
set -uo pipefail

HOST=${GARAGE_HOST:-garage-lan}
N=${N:-20}
SSH=(ssh -o ConnectTimeout=5 -o BatchMode=yes "$HOST")
fails=0

for i in $(seq 1 "$N"); do
    boot_id=$("${SSH[@]}" cat /proc/sys/kernel/random/boot_id) || { echo "can't reach $HOST"; exit 2; }
    echo "[$i/$N] rebooting at $(date +%T)"
    "${SSH[@]}" sudo systemctl reboot >/dev/null 2>&1
    sleep 15
    start=$SECONDS
    until new=$("${SSH[@]}" cat /proc/sys/kernel/random/boot_id 2>/dev/null) && [ "$new" != "$boot_id" ]; do
        if (( SECONDS - start > 240 )); then echo "  not back after 4 min"; exit 1; fi
        sleep 3
    done
    # Give garaged a moment to start, then check the pin and the service.
    sleep 5
    pin=$("${SSH[@]}" pinctrl get 17)
    active=$("${SSH[@]}" systemctl is-active garaged)
    if [[ $pin == *"op dl"* ]] && [ "$active" = active ]; then
        echo "  ok: back in $(( SECONDS - start + 15 )) s | $pin | garaged $active"
    else
        echo "  FAIL: $pin | garaged $active"
        fails=$((fails + 1))
    fi
done

echo "done: $N reboots, $fails failed checks"
[ "$fails" -eq 0 ]
