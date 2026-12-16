#!/bin/bash
# Push device/ to the garage Pi, install it into /opt/garaged/venv, install the
# live-video helper (device/live, Go, cross-compiled here for arm64) to
# /opt/garaged/bin/garaged-live, and install and restart the garaged service
# (device/pi/install.sh).
#
#   scripts/deploy.sh               # over Tailscale (ssh host "garage")
#   GARAGE_HOST=garage-lan scripts/deploy.sh   # over home Wi-Fi
#
# Uses tar over SSH instead of rsync so it works from Git Bash on Windows too.
# Each deploy replaces the whole directory, so files deleted locally are gone
# on the Pi as well.
set -euo pipefail

HOST=${GARAGE_HOST:-garage}
REPO=$(cd "$(dirname "$0")/.." && pwd)

# The helper first, so the restart below picks up a new one.
LIVE_BIN="$REPO/device/live/build/garaged-live"
if command -v go >/dev/null 2>&1; then
    echo "building garaged-live (linux/arm64)"
    (cd "$REPO/device/live" &&
        GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
            -o build/garaged-live ./cmd/garaged-live)
fi
if [ -f "$LIVE_BIN" ]; then
    ssh "$HOST" 'set -euo pipefail
        cat > /tmp/garaged-live.new
        sudo install -D -m 0755 -o root -g root /tmp/garaged-live.new /opt/garaged/bin/garaged-live
        rm -f /tmp/garaged-live.new
        echo "installed /opt/garaged/bin/garaged-live"' < "$LIVE_BIN"
else
    echo "no Go toolchain and no built helper: skipping garaged-live (live video won't start)" >&2
fi

echo "deploying device/ to $HOST"
tar -C "$REPO/device" \
    --exclude=__pycache__ --exclude='*.pyc' --exclude=.venv --exclude=.pytest_cache \
    --exclude=.ruff_cache --exclude='*.egg-info' --exclude=build --exclude=./live \
    -czf - . |
ssh "$HOST" 'set -euo pipefail
    sudo rm -rf /opt/garaged/device.new
    sudo mkdir -p /opt/garaged/device.new
    sudo tar -xzf - -C /opt/garaged/device.new --no-same-owner
    if [ -d /opt/garaged/device ]; then sudo rm -rf /opt/garaged/device.old && sudo mv /opt/garaged/device /opt/garaged/device.old; fi
    sudo mv /opt/garaged/device.new /opt/garaged/device
    sudo rm -rf /opt/garaged/device.old
    if [ ! -x /opt/garaged/venv/bin/python ]; then
        sudo python3 -m venv --system-site-packages /opt/garaged/venv
    fi
    sudo /opt/garaged/venv/bin/pip install -q --disable-pip-version-check /opt/garaged/device
    echo "installed garaged $(/opt/garaged/venv/bin/python -c "import garaged; print(garaged.__version__)")"
    # User, config (first time only), garagectl on PATH, systemd unit, restart.
    sudo bash /opt/garaged/device/pi/install.sh'
