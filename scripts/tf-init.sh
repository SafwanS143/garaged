#!/bin/bash
# Set up Terraform on this laptop: make the state bucket if it doesn't exist
# yet (infra/bootstrap, once per AWS account), then init infra/main against it.
#
#   scripts/tf-init.sh                    # AWS profile "garaged"
#   AWS_PROFILE=other scripts/tf-init.sh
#
# Log in first if the SSO session has expired: aws sso login --profile garaged
set -euo pipefail

export AWS_PROFILE=${AWS_PROFILE:-garaged}
REPO=$(cd "$(dirname "$0")/.." && pwd)

account=$(aws sts get-caller-identity --query Account --output text)
bucket="garaged-tfstate-$account"
echo "AWS account $account, profile $AWS_PROFILE, state bucket $bucket"

if ! aws s3api head-bucket --bucket "$bucket" 2>/dev/null; then
    echo "state bucket not found: creating it with infra/bootstrap"
    (cd "$REPO/infra/bootstrap" && terraform init -input=false && terraform apply)
fi

cd "$REPO/infra/main"
terraform init -input=false -reconfigure -backend-config="bucket=$bucket"
