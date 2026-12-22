# The garage Pi as an AWS IoT thing.
#
# The Pi makes its own key pair and sends only the CSR; AWS signs it here. The
# private key never leaves the Pi, so it is never in Terraform state either.
#
# The policy is least privilege. The certificate can:
#   - connect only as client ID garage-door-1, and only while it is attached
#     to that thing;
#   - receive only <prefix>/commands, /snapshots, /live and /config (the
#     home-access allow-list, lan.tf), and publish only <prefix>/acks,
#     /timings, /wan and /audit (LAN commands, uploaded once back online);
#   - swap itself for short-lived AWS credentials of the live-video role
#     (live.tf), which may only be the master of its own signalling channel;
#   - update and get its own classic shadow, and hear the replies to those.
# It can't publish commands (not even to itself), touch any other topic or
# shadow, or subscribe to shadow/update/delta: the Pi never acts on `desired`.

locals {
  thing  = aws_iot_thing.door.name
  arn    = "arn:aws:iot:${var.region}:${data.aws_caller_identity.me.account_id}"
  shadow = "$aws/things/${var.thing_name}/shadow"

  # Topics the Pi listens on. Subscribe permission is checked against the
  # topic filter, receive against the topic of each message.
  listen = [
    "${var.topic_prefix}/commands",
    "${var.topic_prefix}/snapshots",
    "${var.topic_prefix}/live",
    "${var.topic_prefix}/config", # the allow-list for home access (lan.tf); never published by the Pi
    "${local.shadow}/get/accepted",
    "${local.shadow}/get/rejected",
    "${local.shadow}/update/rejected",
  ]
  publish = [
    "${var.topic_prefix}/acks",
    "${var.topic_prefix}/timings", # per-hop latency of each press (observability.tf)
    "${var.topic_prefix}/wan",     # each internet outage, once it's back (v2.tf)
    "${var.topic_prefix}/audit",   # taps over home Wi-Fi, once it's back (lan.tf)
    "${local.shadow}/get",
    "${local.shadow}/update",
  ]
}

resource "aws_iot_thing" "door" {
  name = var.thing_name
}

resource "aws_iot_certificate" "door" {
  csr    = file("${path.module}/${var.device_csr_file}")
  active = true
}

resource "aws_iot_policy" "door" {
  name = "${var.thing_name}-device"
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = "iot:Connect"
        Resource = "${local.arn}:client/${var.thing_name}"
        Condition = {
          Bool = { "iot:Connection.Thing.IsAttached" = "true" }
        }
      },
      {
        Effect   = "Allow"
        Action   = "iot:Subscribe"
        Resource = [for t in local.listen : "${local.arn}:topicfilter/${t}"]
      },
      {
        Effect   = "Allow"
        Action   = "iot:Receive"
        Resource = [for t in local.listen : "${local.arn}:topic/${t}"]
      },
      {
        Effect   = "Allow"
        Action   = "iot:Publish"
        Resource = [for t in local.publish : "${local.arn}:topic/${t}"]
      },
      {
        # Live video: AWS credentials for the role behind this alias only.
        Effect   = "Allow"
        Action   = "iot:AssumeRoleWithCertificate"
        Resource = aws_iot_role_alias.live.arn
      },
    ]
  })
}

resource "aws_iot_policy_attachment" "door" {
  policy = aws_iot_policy.door.name
  target = aws_iot_certificate.door.arn
}

resource "aws_iot_thing_principal_attachment" "door" {
  thing     = local.thing
  principal = aws_iot_certificate.door.arn
}

data "aws_iot_endpoint" "data" {
  endpoint_type = "iot:Data-ATS"
}
