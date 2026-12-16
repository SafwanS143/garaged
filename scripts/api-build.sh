#!/bin/bash
# Build the Lambdas: static linux/arm64 binaries named "bootstrap" (the
# provided.al2023 runtime runs them). Terraform zips them from api/build/:
#   api/build/bootstrap          garaged-api (the HTTP API)
#   api/build/alerts/bootstrap   garaged-alerts (the open-too-long check)
#
#   scripts/api-build.sh
#   cd infra/main && terraform apply
set -euo pipefail

REPO=$(cd "$(dirname "$0")/.." && pwd)
cd "$REPO/api"

mkdir -p build/alerts
# -trimpath and -buildvcs=false keep each binary the same for the same source,
# so Terraform only redeploys a function when its code changes.
build() {
    GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build \
        -tags lambda.norpc -trimpath -buildvcs=false -ldflags="-s -w" \
        -o "$2" "$1"
    echo "built api/$2 ($(wc -c < "$2") bytes)"
}
build ./cmd/lambda build/bootstrap
build ./cmd/alerts build/alerts/bootstrap
