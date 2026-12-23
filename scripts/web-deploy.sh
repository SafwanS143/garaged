#!/bin/bash
# Build the PWA against the deployed AWS resources and publish it.
#
#   scripts/web-deploy.sh
#
# Reads the door, Cognito and bucket details from `terraform output` (so run
# terraform apply in infra/main first), builds web/ with Vite, uploads it to
# the private web bucket and clears CloudFront's cache.
# Log in first if the SSO session has expired: aws sso login --profile garaged
set -euo pipefail

export AWS_PROFILE=${AWS_PROFILE:-garaged}
REPO=$(cd "$(dirname "$0")/.." && pwd)
tf() { terraform -chdir="$REPO/infra/main" output -raw "$1"; }

# The app calls the API on its own origin (CloudFront passes /doors/*, /me,
# /admin/* and /push/* through), so only the path: /doors/1.
api_url=$(tf api_url)
VITE_API_URL="/doors/${api_url##*/doors/}"
VITE_AUTH_DOMAIN=$(tf auth_domain)
VITE_CLIENT_ID=$(tf app_client_id)
export VITE_API_URL VITE_AUTH_DOMAIN VITE_CLIENT_ID
bucket=$(tf web_bucket)
dist=$(tf web_distribution_id)
app=$(tf app_url)

cd "$REPO/web"
[ -d node_modules ] || npm ci
# On Windows, Git Bash rewrites env values that look like paths ("/doors/1"
# became "C:/Program Files/Git/doors/1") when it starts node. Not here.
MSYS_NO_PATHCONV=1 npm run build

# Refuse to publish a build that calls the API anywhere but /doors/<n>.
if ! grep -qE "apiUrl:\`/doors/[0-9]+\`" dist/assets/index-*.js; then
    echo "built app has the wrong API address; not deploying" >&2
    exit 1
fi

# Hashed assets can be cached for a year; everything else must be checked
# each time, so a new version shows up on the next open. New assets go first
# and old ones last: whichever index.html a phone gets, its files are there.
aws s3 sync dist/assets "s3://$bucket/assets" \
    --cache-control "public, max-age=31536000, immutable"
aws s3 sync dist "s3://$bucket" --delete --exclude "assets/*" \
    --cache-control "no-cache"
aws cloudfront create-invalidation --distribution-id "$dist" --paths "/*" >/dev/null
aws s3 sync dist/assets "s3://$bucket/assets" --delete \
    --cache-control "public, max-age=31536000, immutable"
echo "deployed: $app"
