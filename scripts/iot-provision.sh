#!/bin/bash
# Link the garage Pi to AWS IoT Core. Run on the laptop, after
# scripts/deploy.sh (so the Pi has the keygen script) and scripts/tf-init.sh:
#
#   scripts/iot-provision.sh
#   GARAGE_HOST=garage-lan scripts/iot-provision.sh   # over home Wi-Fi
#
# 1. On the Pi: make the private key (it stays there) and the CSR.
# 2. Copy the CSR to infra/main/device/ (gitignored) and run terraform apply;
#    you confirm the plan.
# 3. Install the signed certificate on the Pi, set iot_endpoint in
#    /etc/garaged/garaged.toml and restart garaged.
#
# Safe to run again: the key, CSR and certificate stay the same.
#
# The thing name and endpoint are filled in here, on the laptop, before the
# command goes over SSH. The name is a constant; the endpoint is checked
# against a strict pattern first.
# shellcheck disable=SC2029
set -euo pipefail

HOST=${GARAGE_HOST:-garage}
THING=garage-door-1
export AWS_PROFILE=${AWS_PROFILE:-garaged}
REPO=$(cd "$(dirname "$0")/.." && pwd)
CSR="$REPO/infra/main/device/$THING.csr"

echo "== 1. key and CSR on $HOST"
mkdir -p "$(dirname "$CSR")"
ssh "$HOST" "sudo bash /opt/garaged/device/pi/iot-keygen.sh $THING" >"$CSR.new"
grep -q 'BEGIN CERTIFICATE REQUEST' "$CSR.new" || { echo "no CSR came back" >&2; exit 1; }
mv "$CSR.new" "$CSR"

echo "== 2. terraform apply"
cd "$REPO/infra/main"
terraform apply
endpoint=$(terraform output -raw iot_endpoint)
[[ "$endpoint" =~ ^[a-z0-9-]+\.iot\.[a-z0-9-]+\.amazonaws\.com$ ]] ||
    { echo "unexpected endpoint: $endpoint" >&2; exit 1; }

echo "== 3. certificate and endpoint on $HOST"
terraform output -raw certificate_pem | ssh "$HOST" 'set -euo pipefail
    sudo tee /etc/garaged/certs/device.crt >/dev/null
    sudo chown root:garaged /etc/garaged/certs/device.crt
    sudo chmod 0644 /etc/garaged/certs/device.crt'
ssh "$HOST" "set -euo pipefail
    conf=/etc/garaged/garaged.toml
    if sudo grep -q '^iot_endpoint *=' \$conf; then
        sudo sed -i 's|^iot_endpoint *=.*|iot_endpoint = \"$endpoint\"|' \$conf
    else
        printf '\n# AWS IoT Core (set by scripts/iot-provision.sh)\niot_endpoint = \"%s\"\n' '$endpoint' | sudo tee -a \$conf >/dev/null
    fi
    sudo systemctl restart garaged
    sleep 4
    sudo journalctl -u garaged --since '-10s' --no-pager -o cat"
echo "done: $THING is linked to $endpoint"
