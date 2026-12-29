# PWA hosting: a private S3 bucket behind CloudFront (origin access control).
# Nothing in the bucket is public; only this distribution can read it.
# scripts/web-deploy.sh builds web/ and uploads it.
#
# The same distribution also passes /doors/*, /me*, /admin/* and /push/* to the API, so
# the app only ever talks to its own origin: no CORS, and the browser policy
# below can allow 'self' and nothing else. Siri and Galaxy shortcuts use this
# address too, so they're behind the WAF (waf.tf).

resource "aws_s3_bucket" "web" {
  bucket = "garaged-web-${data.aws_caller_identity.me.account_id}"
}

resource "aws_s3_bucket_public_access_block" "web" {
  bucket                  = aws_s3_bucket.web.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_ownership_controls" "web" {
  bucket = aws_s3_bucket.web.id
  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_s3_bucket_server_side_encryption_configuration" "web" {
  bucket = aws_s3_bucket.web.id
  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

resource "aws_cloudfront_origin_access_control" "web" {
  name                              = "garaged-web"
  origin_access_control_origin_type = "s3"
  signing_behavior                  = "always"
  signing_protocol                  = "sigv4"
}

# The browser may only talk to this site (the API included), managed login
# and the live-video signalling service, and only load photos from the
# snapshot bucket. No third-party scripts, styles, fonts or frames.
#
# Set by a CloudFront Function rather than a response headers policy: the
# CloudFront flat-rate Free plan (which includes WAF; see waf.tf) doesn't
# allow custom response headers policies. Same headers as before.
locals {
  csp = join("; ", [
    "default-src 'self'",
    "script-src 'self'",
    "style-src 'self'",
    "font-src 'self'",
    "img-src 'self' data: https://${aws_s3_bucket.snapshots.bucket_regional_domain_name}",
    "connect-src 'self' https://${local.auth_domain} wss://*.kinesisvideo.${var.region}.amazonaws.com",
    "manifest-src 'self'",
    "worker-src 'self'",
    "frame-ancestors 'none'",
    "base-uri 'self'",
    "form-action 'self' https://${local.auth_domain}",
  ])
}

resource "aws_cloudfront_function" "headers" {
  name    = "garaged-security-headers"
  runtime = "cloudfront-js-2.0"
  comment = "CSP, HSTS and friends on every response"
  publish = true
  code    = <<-EOT
    function handler(event) {
      var h = event.response.headers;
      h['content-security-policy'] = { value: "${local.csp}" };
      h['strict-transport-security'] = { value: 'max-age=31536000; includeSubDomains' };
      h['x-content-type-options'] = { value: 'nosniff' };
      h['x-frame-options'] = { value: 'DENY' };
      h['referrer-policy'] = { value: 'no-referrer' };
      return event.response;
    }
  EOT
}

data "aws_cloudfront_cache_policy" "optimized" {
  name = "Managed-CachingOptimized"
}

data "aws_cloudfront_cache_policy" "disabled" {
  name = "Managed-CachingDisabled"
}

# Everything from the phone except Host (API Gateway needs its own).
data "aws_cloudfront_origin_request_policy" "api" {
  name = "Managed-AllViewerExceptHostHeader"
}

resource "aws_cloudfront_distribution" "web" {
  enabled             = true
  comment             = "garaged PWA"
  web_acl_id          = aws_wafv2_web_acl.web.arn # waf.tf; needed by the Free plan
  default_root_object = "index.html"
  price_class         = "PriceClass_All" # the flat-rate Free plan allows no other (and charges nothing for edges)
  http_version        = "http2and3"

  origin {
    origin_id                = "web"
    domain_name              = aws_s3_bucket.web.bucket_regional_domain_name
    origin_access_control_id = aws_cloudfront_origin_access_control.web.id
  }

  origin {
    origin_id   = "api"
    domain_name = replace(aws_apigatewayv2_api.api.api_endpoint, "https://", "")
    custom_origin_config {
      http_port              = 80
      https_port             = 443
      origin_protocol_policy = "https-only"
      origin_ssl_protocols   = ["TLSv1.2"]
    }
  }

  # The API: never cached, every header but Host passed on (the
  # Authorization header included).
  dynamic "ordered_cache_behavior" {
    # /me* covers /me and /me/*: the Free plan allows 5 cache behaviors in all.
    for_each = ["/doors/*", "/me*", "/admin/*", "/push/*"]
    content {
      path_pattern             = ordered_cache_behavior.value
      target_origin_id         = "api"
      viewer_protocol_policy   = "https-only"
      allowed_methods          = ["GET", "HEAD", "OPTIONS", "PUT", "POST", "PATCH", "DELETE"]
      cached_methods           = ["GET", "HEAD"]
      compress                 = true
      cache_policy_id          = data.aws_cloudfront_cache_policy.disabled.id
      origin_request_policy_id = data.aws_cloudfront_origin_request_policy.api.id
      function_association {
        event_type   = "viewer-response"
        function_arn = aws_cloudfront_function.headers.arn
      }
    }
  }

  default_cache_behavior {
    target_origin_id       = "web"
    viewer_protocol_policy = "redirect-to-https"
    allowed_methods        = ["GET", "HEAD"]
    cached_methods         = ["GET", "HEAD"]
    compress               = true
    cache_policy_id        = data.aws_cloudfront_cache_policy.optimized.id
    function_association {
      event_type   = "viewer-response"
      function_arn = aws_cloudfront_function.headers.arn
    }
  }

  # No "unknown path -> index.html" rewrite: the app routes with #/ links,
  # and a distribution-wide error rewrite would also swallow the API's
  # 401/403/404 answers.

  restrictions {
    geo_restriction {
      restriction_type = "none"
    }
  }

  viewer_certificate {
    # The default *.cloudfront.net certificate ignores minimum_protocol_version
    # (AWS always reports TLSv1). A custom domain with its own certificate
    # would allow TLSv1.2_2021 (docs/security.md, accepted findings).
    cloudfront_default_certificate = true
  }
}

resource "aws_s3_bucket_policy" "web" {
  bucket = aws_s3_bucket.web.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid       = "CloudFrontOnly"
        Effect    = "Allow"
        Principal = { Service = "cloudfront.amazonaws.com" }
        Action    = "s3:GetObject"
        Resource  = "${aws_s3_bucket.web.arn}/*"
        Condition = { StringEquals = { "AWS:SourceArn" = aws_cloudfront_distribution.web.arn } }
      },
      {
        Sid       = "HttpsOnly"
        Effect    = "Deny"
        Principal = "*"
        Action    = "s3:*"
        Resource  = [aws_s3_bucket.web.arn, "${aws_s3_bucket.web.arn}/*"]
        Condition = { Bool = { "aws:SecureTransport" = "false" } }
      },
    ]
  })
  depends_on = [aws_s3_bucket_public_access_block.web]
}
