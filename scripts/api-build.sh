#!/bin/bash
# Build the API Lambda: a static linux/arm64 binary named "bootstrap" (the
# provided.al2023 runtime runs it). Terraform zips it from api/build/.
#
#   scripts/api-build.sh
#   cd infra/main && terraform apply
set -euo pipefail

REPO=$(cd "$(dirname "$0")/.." && pwd)
cd "$REPO/api"

mkdir -p build
# -trimpath and -buildvcs=false keep the binary the same for the same source,
# so Terraform only redeploys when the code changes.
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build \
    -tags lambda.norpc -trimpath -buildvcs=false -ldflags="-s -w" \
    -o build/bootstrap ./cmd/lambda
echo "built api/build/bootstrap ($(wc -c < build/bootstrap) bytes)"
