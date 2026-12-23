#!/bin/bash
# Push device/ to the garage Pi, install it into /opt/garaged/venv, install the
# Go helpers (device/live and device/lan, cross-compiled here for arm64) to
# /opt/garaged/bin, and install and restart the services (device/pi/install.sh).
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

# The Go helpers first, so the restarts below pick up new ones:
# garaged-live (live video, device/live) and garaged-lan (home access,
# device/lan).
install_helper() { # name, module dir
    local name=$1 dir=$2 bin="$REPO/device/$2/build/$1"
    if command -v go >/dev/null 2>&1; then
        echo "building $name (linux/arm64)"
        (cd "$REPO/device/$dir" &&
            GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
                -o "build/$name" "./cmd/$name")
    fi
    if [ -f "$bin" ]; then
        # $name is one of ours (garaged-live, garaged-lan), filled in here on purpose.
        # shellcheck disable=SC2029
        ssh "$HOST" "set -euo pipefail
            cat > /tmp/$name.new
            sudo install -D -m 0755 -o root -g root /tmp/$name.new /opt/garaged/bin/$name
            rm -f /tmp/$name.new
            echo installed /opt/garaged/bin/$name" < "$bin"
    else
        echo "no Go toolchain and no built $name: skipping it" >&2
    fi
}
install_helper garaged-live live
install_helper garaged-lan lan

echo "deploying device/ to $HOST"
tar -C "$REPO/device" \
    --exclude=__pycache__ --exclude='*.pyc' --exclude=.venv --exclude=.pytest_cache \
    --exclude=.ruff_cache --exclude='*.egg-info' --exclude=build --exclude=./live --exclude=./lan \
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
