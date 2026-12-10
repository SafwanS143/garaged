#!/bin/bash
# Make the Pi's AWS IoT key pair and print its certificate signing request.
# Run on the Pi (scripts/iot-provision.sh does it over SSH):
#
#   sudo bash /opt/garaged/device/pi/iot-keygen.sh [thing-name]
#
# The private key is made here and never leaves the Pi; only the CSR is
# printed. Running it again keeps the key and prints the same CSR (an ECDSA
# CSR comes out different every time it's signed, and Terraform would then
# replace the certificate). To rotate the key, delete device.key and
# device.csr, run this again, then scripts/iot-provision.sh.
set -euo pipefail

[ "$(id -u)" -eq 0 ] || { echo "run with sudo" >&2; exit 1; }
THING=${1:-garage-door-1}
[[ "$THING" =~ ^[A-Za-z0-9_-]{1,64}$ ]] || { echo "bad thing name: $THING" >&2; exit 1; }
getent group garaged >/dev/null || { echo "no garaged user yet: run scripts/deploy.sh first" >&2; exit 1; }

DIR=/etc/garaged/certs
KEY=$DIR/device.key
CSR=$DIR/device.csr
CA=$DIR/AmazonRootCA1.pem

# Only garaged (and root) can read the key. The login user is in group
# garaged for garagectl, so the key is owner-only, not group-readable.
install -d -m 0750 -o root -g garaged "$DIR"

if [ ! -s "$KEY" ]; then
    rm -f "$CSR"
    (umask 077 && openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$KEY.new")
    mv "$KEY.new" "$KEY"
    echo "made a new P-256 key in $KEY" >&2
fi
chown garaged:garaged "$KEY"
chmod 0400 "$KEY"

if [ ! -s "$CSR" ]; then
    openssl req -new -key "$KEY" -subj "/CN=$THING" -out "$CSR"
    echo "made $CSR" >&2
fi
chmod 0644 "$CSR"

# Trust only Amazon's root for the IoT endpoint, not the whole system bundle.
# Debian's ca-certificates package ships it, so no download is needed.
if [ ! -s "$CA" ]; then
    cp /usr/share/ca-certificates/mozilla/Amazon_Root_CA_1.crt "$CA"
    chmod 0644 "$CA"
    echo "installed $CA" >&2
fi

cat "$CSR"
