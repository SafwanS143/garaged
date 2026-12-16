output "iot_endpoint" {
  value       = data.aws_iot_endpoint.data.endpoint_address
  description = "MQTT endpoint for the Pi (iot_endpoint in /etc/garaged/garaged.toml)."
}

output "thing_name" {
  value = aws_iot_thing.door.name
}

output "topic_prefix" {
  value = var.topic_prefix
}

output "certificate_id" {
  value = aws_iot_certificate.door.id
}

# A certificate is public (it's sent on every TLS handshake); the provider
# marks it sensitive anyway. Read it with `terraform output -raw certificate_pem`.
# The matching private key exists only on the Pi.
output "certificate_pem" {
  value     = aws_iot_certificate.door.certificate_pem
  sensitive = true
}

output "api_url" {
  value       = "${aws_apigatewayv2_api.api.api_endpoint}/doors/${local.door}"
  description = "Base URL for one door: POST <url>/commands, GET <url>/status."
}

output "tokens_table" {
  value       = aws_dynamodb_table.tokens.name
  description = "Device token hashes (scripts/tokens.py)."
}

output "snapshot_bucket" {
  value       = aws_s3_bucket.snapshots.bucket
  description = "Private bucket for the Pi's photos (7-day expiry)."
}

output "app_url" {
  value       = "https://${aws_cloudfront_distribution.web.domain_name}"
  description = "The PWA. Open it on a phone and add it to the home screen."
}

output "web_bucket" {
  value = aws_s3_bucket.web.bucket
}

output "web_distribution_id" {
  value = aws_cloudfront_distribution.web.id
}

output "user_pool_id" {
  value = aws_cognito_user_pool.family.id
}

output "app_client_id" {
  value = aws_cognito_user_pool_client.pwa.id
}

output "auth_domain" {
  value       = local.auth_domain
  description = "Managed login (sign-in and passkey pages)."
}

output "people_table" {
  value = aws_dynamodb_table.people.name
}

output "live_credentials_endpoint" {
  value       = data.aws_iot_endpoint.credentials.endpoint_address
  description = "IoT credentials provider (live_credentials_endpoint in /etc/garaged/garaged.toml)."
}

output "live_role_alias" {
  value = aws_iot_role_alias.live.alias
}

output "live_channel_arn" {
  value = local.live_channel_arn
}
