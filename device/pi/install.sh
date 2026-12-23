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
    grep -q 'ok installed' <<<"$(dpkg-query -W -f='${Status}' "$pkg" 2>/dev/null)" || missing+=("$pkg")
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

# The camera's frame ring (/dev/shm/garaged-frames) and the collected frames
# are group garaged-frames: readable by the frame collector (garaged-vision)
# and the login user, without the control socket (group garaged).
getent group garaged-frames >/dev/null || groupadd --system garaged-frames
usermod -aG garaged-frames garaged
# The frame collector's own user: no shell, no home, no gpio/video/garaged.
if ! id garaged-vision >/dev/null 2>&1; then
    useradd --system --gid garaged-frames --home-dir /var/lib/garaged-vision --no-create-home \
        --shell /usr/sbin/nologin garaged-vision
    echo "created user garaged-vision"
fi

# The night watch's settings (hours, on/off): garaged writes, garaged-vision reads.
install -d -m 2750 -o garaged -g garaged-frames /var/lib/garaged/vision

# Home access (docs/lan.md): garaged-lan's own user, with no shell, no home
# and none of the groups above. garaged joins group garaged-lan to share the
# LAN socket and the allow-list with it.
getent group garaged-lan >/dev/null || groupadd --system garaged-lan
if ! id garaged-lan >/dev/null 2>&1; then
    useradd --system --gid garaged-lan --home-dir /var/lib/garaged-lan --no-create-home \
        --shell /usr/sbin/nologin garaged-lan
    echo "created user garaged-lan"
fi
usermod -aG garaged-lan garaged
install -d -m 2750 -o garaged -g garaged-lan /var/lib/garaged/lan  # setgid: files stay group garaged-lan

# The login user may use garagectl (the socket is group garaged) without sudo,
# and its camera tools (garagectl frames / roi / motion, group garaged-frames).
for g in garaged garaged-frames; do
    if ! grep -qw "$g" <<<"$(id -nG "$LOGIN_USER")"; then
        usermod -aG "$g" "$LOGIN_USER"
        echo "added $LOGIN_USER to group $g: log in again for garagectl to use it without sudo"
    fi
done

install -d -m 0755 /etc/garaged
if [ ! -e /etc/garaged/garaged.toml ]; then
    install -m 0644 "$HERE/garaged.toml" /etc/garaged/garaged.toml
    echo "installed /etc/garaged/garaged.toml"
fi

ln -sfn /opt/garaged/venv/bin/garagectl /usr/local/bin/garagectl

# The night watch (docs/vision.md): its runtime, in a folder of its own that
# only garaged-vision has on its path. Installed again only when the pinned
# version changes. Without it, or offline, the frame collector still runs.
ML=/opt/garaged/ml
if ! cmp -s "$HERE/vision-requirements.txt" "$ML/installed.txt"; then
    rm -rf "$ML.new"
    if /opt/garaged/venv/bin/pip install -q --disable-pip-version-check --no-deps \
        --only-binary :all: --require-hashes --target "$ML.new" -r "$HERE/vision-requirements.txt"; then
        install -m 0644 "$HERE/vision-requirements.txt" "$ML.new/installed.txt"
        rm -rf "$ML"
        mv "$ML.new" "$ML"
        echo "installed the night watch's runtime in $ML"
    else
        rm -rf "$ML.new"
        echo "WARNING: couldn't install the night watch's runtime; cats won't be seen" >&2
    fi
fi

install -m 0644 "$HERE/garaged.service" /etc/systemd/system/garaged.service
install -m 0644 "$HERE/garaged-vision.service" /etc/systemd/system/garaged-vision.service
install -m 0644 "$HERE/garaged-lan.service" /etc/systemd/system/garaged-lan.service
systemctl daemon-reload
systemctl enable -q garaged.service garaged-vision.service
systemctl restart garaged.service
systemctl restart garaged-vision.service
# garaged-lan only once its binary is there (scripts/deploy.sh builds it) and
# garaged has its LAN socket (lan_socket in garaged.toml).
if [ -x /opt/garaged/bin/garaged-lan ] && grep -qE '^\s*lan_socket\s*=' /etc/garaged/garaged.toml; then
    systemctl enable -q garaged-lan.service
    systemctl restart garaged-lan.service
    echo "garaged-lan: $(systemctl is-active garaged-lan.service)"
else
    echo "garaged-lan not started: no binary, or no lan_socket in /etc/garaged/garaged.toml"
fi
sleep 1
systemctl --no-pager --lines=8 status garaged.service || true
