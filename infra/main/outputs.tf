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
