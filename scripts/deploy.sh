#!/bin/bash
# Push device/ to the garage Pi, install it into /opt/garaged/venv and restart
# the service (if it's installed yet).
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

echo "deploying device/ to $HOST"
tar -C "$REPO/device" \
    --exclude=__pycache__ --exclude='*.pyc' --exclude=.venv --exclude=.pytest_cache \
    --exclude=.ruff_cache --exclude='*.egg-info' --exclude=build \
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
    if systemctl list-unit-files -q garaged.service >/dev/null 2>&1; then
        sudo systemctl restart garaged.service
        systemctl --no-pager --lines=5 status garaged.service
    else
        echo "garaged.service not installed yet (session 2), nothing to restart"
    fi'
