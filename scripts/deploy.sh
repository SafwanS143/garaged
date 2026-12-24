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

# The night watch's model (docs/vision.md): not in git, but its SHA-256 is.
# From ml/weights (ml/export.py) or, failing that, the GitHub release. The Pi
# only gets files that match, and only when it doesn't have them yet.
MODELS=https://github.com/SafwanS143/garaged/releases/download/vision-yolo26s-1
install_model() {
    local sums="$REPO/device/garaged/model.sha256" dir="$REPO/ml/weights" name
    if ssh "$HOST" 'cd /opt/garaged/models 2>/dev/null && sha256sum --status -c -' < "$sums"; then
        return 0
    fi
    mkdir -p "$dir"
    if ! (cd "$dir" && sha256sum --status -c "$sums" 2>/dev/null); then
        while read -r _ name; do
            echo "downloading $name"
            curl -fsSL "$MODELS/$name" -o "$dir/$name" || return 1
        done < "$sums"
        (cd "$dir" && sha256sum --status -c "$sums") || return 1
    fi
    echo "copying the night watch's model"
    # shellcheck disable=SC2046  # file names from our own list, no spaces
    tar -C "$dir" -cf - $(awk '{print $2}' "$sums") | ssh "$HOST" 'set -euo pipefail
        sudo install -d -m 0755 /opt/garaged/models
        sudo tar -xf - -C /opt/garaged/models --no-same-owner --no-same-permissions'
}
install_model || echo "WARNING: no model that matches device/garaged/model.sha256: the night watch stays off" >&2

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
