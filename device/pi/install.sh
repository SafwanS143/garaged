#!/bin/bash
# Install or update the garaged service on the Pi. scripts/deploy.sh runs this
# after copying device/ to /opt/garaged/device and installing the package into
# /opt/garaged/venv. Safe to run any number of times.
set -euo pipefail

[ "$(id -u)" -eq 0 ] || { echo "run with sudo" >&2; exit 1; }
HERE=$(cd "$(dirname "$0")" && pwd)
LOGIN_USER=${LOGIN_USER:-${SUDO_USER:-$(id -nu 1000)}}

missing=()
# picamera2 without its recommends: those pull in a desktop (Qt, previews).
for pkg in python3-gpiozero python3-lgpio python3-paho-mqtt python3-picamera2; do
    dpkg-query -W -f='${Status}' "$pkg" 2>/dev/null | grep -q 'ok installed' || missing+=("$pkg")
done
if [ ${#missing[@]} -gt 0 ]; then
    echo "installing ${missing[*]}"
    apt-get update -q
    DEBIAN_FRONTEND=noninteractive apt-get -y -q install --no-install-recommends "${missing[@]}"
fi

# A system user that can use the GPIO and the camera, and nothing else.
getent group garaged >/dev/null || groupadd --system garaged
if ! id garaged >/dev/null 2>&1; then
    useradd --system --gid garaged --home-dir /var/lib/garaged --no-create-home \
        --shell /usr/sbin/nologin garaged
    echo "created user garaged"
fi
usermod -aG gpio,video garaged

# The login user may use garagectl (the socket is group garaged) without sudo.
if ! id -nG "$LOGIN_USER" | grep -qw garaged; then
    usermod -aG garaged "$LOGIN_USER"
    echo "added $LOGIN_USER to group garaged: log in again for garagectl to work without sudo"
fi

install -d -m 0755 /etc/garaged
if [ ! -e /etc/garaged/garaged.toml ]; then
    install -m 0644 "$HERE/garaged.toml" /etc/garaged/garaged.toml
    echo "installed /etc/garaged/garaged.toml"
fi

ln -sfn /opt/garaged/venv/bin/garagectl /usr/local/bin/garagectl

install -m 0644 "$HERE/garaged.service" /etc/systemd/system/garaged.service
systemctl daemon-reload
systemctl enable -q garaged.service
systemctl restart garaged.service
sleep 1
systemctl --no-pager --lines=8 status garaged.service || true
