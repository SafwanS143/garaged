# AWS WAF in front of CloudFront (session 11).
#
# Cost: US$0. The distribution is on CloudFront's flat-rate Free plan (chosen
# in the console: Terraform's AWS provider can't subscribe a plan yet), which
# covers "the AWS WAF web ACL, custom rules, AWS Managed Rules, and request
# fees for the web ACL associated with your distribution". The plan allows 5
# rules and needs a web ACL attached. Without the plan this ACL would cost
# about US$9/month, so if the distribution ever goes back to pay-as-you-go,
# remove this file (docs/security.md).
#
# Covers the app and anything calling the app's address (Siri and Galaxy
# shortcuts use it since session 10). Calls straight to API Gateway (Google
# Home's fulfillment, old shortcuts) aren't covered: WAF can't attach to HTTP
# APIs. They still get API Gateway's throttle and the Lambda's own limits.

provider "aws" {
  alias  = "us_east_1" # web ACLs for CloudFront live in us-east-1
  region = "us-east-1"
  default_tags {
    tags = {
      project    = "garaged"
      managed_by = "terraform"
    }
  }
}

locals {
  # Requests per 5 minutes per IP. The app polls status every 5 s (1.5 s
  # just after a tap), so a phone uses up to ~200; a house of phones behind
  # one router stays well under this. A script hammering the API doesn't.
  waf_rate_limit = 2000

  # The common rule set starts in COUNT mode: it's the one with false
  # positives (body size, user agents), and a blocked tap at the garage door
  # is worse than a logged one. Switch to block after the soak week once the
  # sampled requests in the WAF console show nothing of ours matching.
  waf_common_count = true
}

resource "aws_wafv2_web_acl" "web" {
  provider    = aws.us_east_1
  name        = "garaged-web"
  description = "garaged PWA and API through CloudFront"
  scope       = "CLOUDFRONT"

  default_action {
    allow {}
  }

  # 1. Too many requests from one IP.
  rule {
    name     = "rate-per-ip"
    priority = 0
    action {
      block {}
    }
    statement {
      rate_based_statement {
        limit                 = local.waf_rate_limit
        evaluation_window_sec = 300
        aggregate_key_type    = "IP"
      }
    }
    visibility_config {
      cloudwatch_metrics_enabled = true
      metric_name                = "garaged-rate-per-ip"
      sampled_requests_enabled   = true
    }
  }

  # 2. IPs AWS has seen attacking (bots, scanners).
  rule {
    name     = "aws-ip-reputation"
    priority = 1
    override_action {
      none {}
    }
    statement {
      managed_rule_group_statement {
        vendor_name = "AWS"
        name        = "AWSManagedRulesAmazonIpReputationList"
      }
    }
    visibility_config {
      cloudwatch_metrics_enabled = true
      metric_name                = "garaged-ip-reputation"
      sampled_requests_enabled   = true
    }
  }

  # 3. Request patterns known to exploit software (Log4Shell and friends).
  rule {
    name     = "aws-known-bad-inputs"
    priority = 2
    override_action {
      none {}
    }
    statement {
      managed_rule_group_statement {
        vendor_name = "AWS"
        name        = "AWSManagedRulesKnownBadInputsRuleSet"
      }
    }
    visibility_config {
      cloudwatch_metrics_enabled = true
      metric_name                = "garaged-known-bad-inputs"
      sampled_requests_enabled   = true
    }
  }

  # 4. OWASP-style common attacks (counting for now; see above).
  rule {
    name     = "aws-common"
    priority = 3
    override_action {
      dynamic "count" {
        for_each = local.waf_common_count ? [1] : []
        content {}
      }
      dynamic "none" {
        for_each = local.waf_common_count ? [] : [1]
        content {}
      }
    }
    statement {
      managed_rule_group_statement {
        vendor_name = "AWS"
        name        = "AWSManagedRulesCommonRuleSet"
      }
    }
    visibility_config {
      cloudwatch_metrics_enabled = true
      metric_name                = "garaged-common"
      sampled_requests_enabled   = true
    }
  }

  visibility_config {
    cloudwatch_metrics_enabled = true
    metric_name                = "garaged-web"
    sampled_requests_enabled   = true
  }
}
