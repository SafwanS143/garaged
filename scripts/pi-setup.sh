#!/bin/bash
# Base setup for the garage Pi (Raspberry Pi 5, Raspberry Pi OS / Debian 64-bit).
# Safe to run any number of times: every step checks before it changes anything.
#
# From the laptop, in the repo root:
#   tar -c scripts | ssh garage 'mkdir -p ~/garaged && tar -x -C ~/garaged'
#   ssh garage sudo ~/garaged/scripts/pi-setup.sh
#
# Settings (environment variables):
#   WIFI_BAND=bg|a|""  pin Wi-Fi to 2.4 GHz (bg, default), 5 GHz (a) or let it pick ("")
#   WIFI_COUNTRY=CA    regulatory domain
#   SKIP_UPGRADE=1     skip apt full-upgrade
#
# It never reconnects Wi-Fi or reboots by itself. It prints when a reboot is needed.
set -euo pipefail

HOSTNAME_NEW=garage
WIFI_BAND=${WIFI_BAND-bg}
WIFI_COUNTRY=${WIFI_COUNTRY:-CA}
CONFIG_TXT=/boot/firmware/config.txt
HERE=$(cd "$(dirname "$0")" && pwd)
LOGIN_USER=${LOGIN_USER:-${SUDO_USER:-$(id -nu 1000)}}  # the person who logs in (not root)
REBOOT_REASONS=()

[ "$(id -u)" -eq 0 ] || { echo "run with sudo" >&2; exit 1; }
step() { printf '\n== %s\n' "$*"; }

step "Fleetwright off (stays on the card)"
if command -v docker >/dev/null && systemctl is-active -q docker; then
    if docker inspect fleet-gateway >/dev/null 2>&1; then
        docker update --restart=no fleet-gateway >/dev/null
        docker stop fleet-gateway >/dev/null || true
    fi
fi
for unit in docker.service docker.socket containerd.service mosquitto.service; do
    if systemctl list-unit-files -q "$unit" >/dev/null 2>&1 && systemctl is-enabled -q "$unit" 2>/dev/null; then
        systemctl disable --now "$unit"
    fi
done
# Demo Fleetwright again: sudo systemctl enable --now docker mosquitto && docker start fleet-gateway
[ "$(systemctl get-default)" = multi-user.target ] || systemctl set-default multi-user.target

step "Hostname: $HOSTNAME_NEW"
if [ "$(hostname)" != "$HOSTNAME_NEW" ]; then
    hostnamectl set-hostname "$HOSTNAME_NEW"
fi
if ! grep -qE "^127\.0\.1\.1\s+$HOSTNAME_NEW\$" /etc/hosts; then
    if grep -q '^127\.0\.1\.1' /etc/hosts; then
        sed -i "s/^127\.0\.1\.1\s.*/127.0.1.1\t$HOSTNAME_NEW/" /etc/hosts
    else
        printf '127.0.1.1\t%s\n' "$HOSTNAME_NEW" >> /etc/hosts
    fi
fi

step "Timezone"
[ "$(timedatectl show -p Timezone --value)" = America/Toronto ] || timedatectl set-timezone America/Toronto

step "Packages"
export DEBIAN_FRONTEND=noninteractive
apt-get update -q
if [ "${SKIP_UPGRADE:-0}" != 1 ]; then
    apt-get -y -q -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold full-upgrade
fi
apt-get -y -q install unattended-upgrades apt-listchanges iw rfkill python3-venv curl nftables lynis
cat > /etc/apt/apt.conf.d/20auto-upgrades <<'EOF'
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
EOF
install -m 0644 "$HERE/pi/52-garaged-upgrades.conf" /etc/apt/apt.conf.d/
systemctl enable -q --now unattended-upgrades

step "Kernel and network hardening (sysctl, unused protocols)"
install -m 0644 "$HERE/pi/90-garaged-hardening.conf" /etc/sysctl.d/
install -m 0644 "$HERE/pi/garaged-blacklist.conf" /etc/modprobe.d/
sysctl -q --system

step "Tailscale"
if ! command -v tailscale >/dev/null; then
    # shellcheck source=/dev/null
    . /etc/os-release
    curl -fsSL "https://pkgs.tailscale.com/stable/debian/${VERSION_CODENAME}.noarmor.gpg" \
        -o /usr/share/keyrings/tailscale-archive-keyring.gpg
    curl -fsSL "https://pkgs.tailscale.com/stable/debian/${VERSION_CODENAME}.tailscale-keyring.list" \
        -o /etc/apt/sources.list.d/tailscale.list
    apt-get update -q
    apt-get -y -q install tailscale
fi
systemctl enable -q --now tailscaled
if tailscale status >/dev/null 2>&1; then
    echo "logged in as $(tailscale status --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["Self"]["DNSName"])')"
else
    echo "NOT LOGGED IN: run 'sudo tailscale up' and open the link it prints."
fi

step "SSH: keys only"
AUTH_KEYS=$(getent passwd "$LOGIN_USER" | cut -d: -f6)/.ssh/authorized_keys
if [ -s "$AUTH_KEYS" ]; then
    cat > /etc/ssh/sshd_config.d/10-garaged.conf <<'EOF'
# garaged: key login only. sshd uses the first value it reads, and this file is
# read before the main config.
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin no

# Session 11 (ssh-audit, dev-sec ssh-baseline): modern algorithms only (no
# NIST curves, no SHA-1 or 64-bit MACs), post-quantum key exchange first, and
# no forwarding: this box is only ever logged into for admin.
HostKey /etc/ssh/ssh_host_ed25519_key
HostKey /etc/ssh/ssh_host_rsa_key
HostKeyAlgorithms ssh-ed25519,rsa-sha2-512,rsa-sha2-256
KexAlgorithms mlkem768x25519-sha256,sntrup761x25519-sha512,sntrup761x25519-sha512@openssh.com,curve25519-sha256,curve25519-sha256@libssh.org
Ciphers chacha20-poly1305@openssh.com,aes256-gcm@openssh.com,aes128-gcm@openssh.com
MACs hmac-sha2-512-etm@openssh.com,hmac-sha2-256-etm@openssh.com,umac-128-etm@openssh.com
X11Forwarding no
AllowTcpForwarding no
AllowAgentForwarding no
PermitTunnel no
MaxAuthTries 3
MaxSessions 2
LogLevel VERBOSE
TCPKeepAlive no
LoginGraceTime 30
ClientAliveInterval 300
ClientAliveCountMax 2
EOF
    echo "AllowUsers $LOGIN_USER" >> /etc/ssh/sshd_config.d/10-garaged.conf
    sshd -t
    systemctl reload ssh
    sshd -T | grep -E '^(passwordauthentication|permitrootlogin|allowusers|x11forwarding|allowtcpforwarding) '
else
    echo "SKIPPED: $AUTH_KEYS is empty; password login stays on so you aren't locked out."
fi

step "GPIO17 (relay) low from early boot"
if ! grep -qE '^gpio=17=op,dl' "$CONFIG_TXT"; then
    printf '\n[all]\n# garaged: relay pin is an output driven low from early boot\ngpio=17=op,dl\n' >> "$CONFIG_TXT"
fi
pinctrl get 17
# The line only takes effect at boot; until then the pin isn't driven low.
grep -q 'op dl' <<<"$(pinctrl get 17)" || REBOOT_REASONS+=("gpio17 not yet low")

step "Hardware watchdog"
mkdir -p /etc/systemd/system.conf.d
# 90- so it's read after Raspberry Pi OS's own 40-rpi-enable-watchdog.conf (1 min); the last one wins.
WD=/etc/systemd/system.conf.d/90-garaged-watchdog.conf
rm -f /etc/systemd/system.conf.d/10-garaged-watchdog.conf
if ! grep -qs '^RuntimeWatchdogSec=15s' "$WD"; then
    printf '[Manager]\nRuntimeWatchdogSec=15s\nRebootWatchdogSec=2min\n' > "$WD"
fi
[ "$(systemctl show -p RuntimeWatchdogUSec --value)" = 15s ] || REBOOT_REASONS+=("watchdog not at 15s yet")
step "Wi-Fi"
WIFI_PROFILE=$(nmcli -t -f NAME,TYPE connection show | awk -F: '$2=="802-11-wireless" {print $1; exit}')
if [ -n "$WIFI_PROFILE" ]; then
    # Settings are saved now and take effect on the next connect; no reconnect here.
    nmcli connection modify "$WIFI_PROFILE" \
        802-11-wireless.powersave 2 \
        connection.autoconnect yes \
        connection.autoconnect-retries 0 \
        802-11-wireless.band "$WIFI_BAND"
    echo "'$WIFI_PROFILE': $(nmcli -g 802-11-wireless.powersave,802-11-wireless.band,connection.autoconnect-retries connection show "$WIFI_PROFILE" | tr '\n' ' ')"
    # Turn power saving off on the live link too, without reconnecting.
    iw dev wlan0 set power_save off 2>/dev/null || true
else
    echo "no Wi-Fi profile found; connect with 'sudo nmtui' and run this again"
fi
raspi-config nonint do_wifi_country "$WIFI_COUNTRY"
iw dev wlan0 get power_save || true

step "Bluetooth off (shares the radio chip with Wi-Fi)"
rfkill block bluetooth
for unit in bluetooth.service hciuart.service; do
    if systemctl is-enabled -q "$unit" 2>/dev/null; then systemctl disable --now "$unit"; fi
done

step "Wi-Fi watchdog and ping logger"
install -m 0755 "$HERE/pi/wifi-watchdog.sh" /usr/local/sbin/wifi-watchdog
install -m 0755 "$HERE/pi/pinglog.sh" /usr/local/sbin/pinglog
install -m 0644 "$HERE/pi/wifi-watchdog.service" "$HERE/pi/wifi-watchdog.timer" "$HERE/pi/pinglog.service" /etc/systemd/system/
systemctl daemon-reload
systemctl enable -q --now wifi-watchdog.timer
echo "wifi-watchdog.timer: $(systemctl is-active wifi-watchdog.timer)"

step "Firewall: nothing in except Tailscale and SSH from the home network"
install -m 0644 "$HERE/pi/firewall.nft" /etc/garaged-firewall.nft
install -m 0644 "$HERE/pi/garaged-firewall.service" /etc/systemd/system/
nft -c -f /etc/garaged-firewall.nft # check it before loading
systemctl daemon-reload
systemctl enable -q garaged-firewall
systemctl restart garaged-firewall # open connections (this SSH session) stay up
echo "garaged-firewall: $(systemctl is-active garaged-firewall)"

step "Persistent journal (so logs survive a reboot)"
mkdir -p /etc/systemd/journald.conf.d
JC=/etc/systemd/journald.conf.d/90-garaged.conf
rm -f /etc/systemd/journald.conf.d/10-garaged.conf
if ! grep -qs '^Storage=persistent' "$JC"; then
    printf '[Journal]\nStorage=persistent\nSystemMaxUse=200M\n' > "$JC"
    systemctl restart systemd-journald
fi

echo
if [ ${#REBOOT_REASONS[@]} -gt 0 ]; then
    echo "REBOOT NEEDED (${REBOOT_REASONS[*]}): sudo reboot"
else
    echo "Done. No reboot needed."
fi
