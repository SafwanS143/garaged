#!/bin/bash
# Overnight Wi-Fi test: ping the router every 10 s and append one CSV line per
# ping to /var/log/pinglog.csv (utc_time,rtt_ms or LOST,signal_dbm,cpu_c).
# Run as a service:  sudo systemctl start pinglog   (stop it after the test)
# Summary:           scripts/pi/pinglog-report.py
set -u
OUT=${OUT:-/var/log/pinglog.csv}
[ -f "$OUT" ] || echo "time,rtt_ms,signal_dbm,cpu_c" > "$OUT"
while true; do
    gw=$(ip -4 route show default 2>/dev/null | awk '/default/ {print $3; exit}')
    rtt=LOST
    if [ -n "$gw" ]; then
        r=$(ping -c 1 -W 2 "$gw" 2>/dev/null | sed -n 's/.*time=\([0-9.]*\).*/\1/p')
        [ -n "$r" ] && rtt=$r
    fi
    sig=$(iw dev wlan0 link 2>/dev/null | awk '/signal:/ {print $2}')
    temp=$(awk '{printf "%.1f", $1 / 1000}' /sys/class/thermal/thermal_zone0/temp 2>/dev/null)
    echo "$(date -u +%FT%TZ),$rtt,${sig:-},${temp:-}" >> "$OUT"
    sleep 10
done
