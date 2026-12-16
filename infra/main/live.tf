# Live video: WebRTC through Kinesis Video Streams (session 8b).
#
# AWS runs the signalling (how a phone and the Pi find each other) and the
# TURN relay (for networks that block a direct path). Video goes peer to peer
# when it can. The Pi only ever connects out, as it does to IoT Core.
#
#   phone --POST /doors/1/live--> Lambda: audit, MQTT "start" to the Pi, and a
#                                 viewer URL for the channel, signed by the Lambda
#   Pi    <--MQTT <prefix>/live-- starts the camera and garaged-live (the master)
#   phone <==WebRTC (H.264)==>    Pi
#
# Cost: US$0.03 a month for the channel in any month it's used, plus
# US$0.12 per 1,000 TURN minutes (only when relayed) and US$2.25 per million
# signalling messages (~25 per viewing). Family use is a few cents a month.

locals {
  live_channel = var.thing_name # garage-door-1; the role below relies on this
}

# The AWS provider has no signalling-channel resource; CloudFormation does.
resource "aws_cloudformation_stack" "live" {
  name = "garaged-live-${var.thing_name}"
  template_body = jsonencode({
    AWSTemplateFormatVersion = "2010-09-09"
    Description              = "garaged: WebRTC signalling channel for ${var.thing_name} (managed by Terraform)"
    Resources = {
      Channel = {
        Type = "AWS::KinesisVideo::SignalingChannel"
        Properties = {
          Name = local.live_channel
          Type = "SINGLE_MASTER"
          # How long an offer waits for the Pi if it's still starting up.
          # The app re-sends its offer every 2 s anyway.
          MessageTtlSeconds = 30
        }
      }
    }
    Outputs = {
      Arn = { Value = { "Fn::GetAtt" = ["Channel", "Arn"] } }
    }
  })
}

locals {
  live_channel_arn = aws_cloudformation_stack.live.outputs["Arn"]
}

# -- The Pi's AWS credentials: IoT credentials provider -----------------------------
#
# The Pi swaps its device certificate for short-lived credentials of this
# role (1 hour), so no AWS keys are stored on it. The role may use only the
# channel named after the thing that asked: ${credentials-iot:ThingName} is
# filled in by AWS from the certificate's thing, not chosen by the Pi.

resource "aws_iam_role" "live_device" {
  name = "garaged-live-device"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "credentials.iot.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role_policy" "live_device" {
  name = "garaged-live-device"
  role = aws_iam_role.live_device.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid    = "MasterOfOwnChannel"
      Effect = "Allow"
      Action = [
        "kinesisvideo:DescribeSignalingChannel",
        "kinesisvideo:GetSignalingChannelEndpoint",
        "kinesisvideo:GetIceServerConfig",
        "kinesisvideo:ConnectAsMaster",
      ]
      Resource = "arn:aws:kinesisvideo:${var.region}:${data.aws_caller_identity.me.account_id}:channel/$${credentials-iot:ThingName}/*"
    }]
  })
}

resource "aws_iot_role_alias" "live" {
  alias               = "${var.thing_name}-live"
  role_arn            = aws_iam_role.live_device.arn
  credential_duration = 3600
}

data "aws_iot_endpoint" "credentials" {
  endpoint_type = "iot:CredentialProvider"
}
