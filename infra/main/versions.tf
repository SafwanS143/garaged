terraform {
  required_version = ">= 1.10" # S3 native locking (use_lockfile)
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
    archive = {
      source  = "hashicorp/archive"
      version = "~> 2.7"
    }
  }

  # Partial config: the bucket name contains the account ID, so it's passed at
  # init time instead of being committed. Run scripts/tf-init.sh, which does
  #   terraform init -backend-config="bucket=garaged-tfstate-<account id>"
  backend "s3" {
    key          = "main/terraform.tfstate"
    region       = "ca-central-1"
    encrypt      = true
    use_lockfile = true
  }
}

provider "aws" {
  region = var.region
  default_tags {
    tags = {
      project    = "garaged"
      managed_by = "terraform"
    }
  }
}

data "aws_caller_identity" "me" {}
