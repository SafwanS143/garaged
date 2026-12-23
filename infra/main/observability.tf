# Observability (session 11): per-hop latency, the Pi's health, alarms to
# email, one dashboard. See docs/observability.md.
#
# Cost: everything here sits inside CloudWatch's always-free tier (10 custom
# metrics, 10 alarms, 3 dashboards, 1,000 SNS emails a month). The latency
# metrics only exist in the hours someone pressed the door, and custom metrics
# are billed per hour they have data, so they add almost nothing even past the
# free 10.

variable "alarm_email" {
  type        = string
  default     = ""
  description = "Where alarm emails go. Set it in terraform.tfvars (not committed); empty = no email subscription. Confirm the subscription from the email AWS sends."
}

locals {
  metric_ns = "garaged"

  # The Pi's per-press timings message (docs/iot.md) -> one metric each.
  hops = {
    lambda_ms        = "LambdaMs"      # API Gateway in -> Lambda publishes the command
    mqtt_ms          = "MqttMs"        # publish -> Pi receives (IoT Core + Wi-Fi)
    pi_ms            = "PiMs"          # Pi receives -> relay closes
    motion_ms        = "MotionMs"      # relay -> reed lets go: the door is moving
    tap_to_relay_ms  = "TapToRelayMs"  # API in -> relay
    tap_to_motion_ms = "TapToMotionMs" # API in -> door moving: the done-when number
    motion_check_ms  = "MotionCheckMs" # v2: the camera check before a blind press (Pi only)
  }
}

# -- per-hop latency: timings -> CloudWatch ----------------------------------------------

# One rule per hop: a hop the message doesn't have (no motion after a stop,
# no api_at from the IoT console) is skipped by the WHERE instead of failing
# the action. The cloudwatch_metric action can't add dimensions, so these
# metrics have none.
resource "aws_iot_topic_rule" "hop" {
  for_each    = local.hops
  name        = "garaged_hop_${each.key}"
  enabled     = true
  sql_version = "2016-03-23"
  sql         = "SELECT ${each.key} FROM '${var.topic_prefix}/timings' WHERE NOT isUndefined(${each.key})"

  cloudwatch_metric {
    role_arn         = aws_iam_role.acks_rule.arn
    metric_namespace = local.metric_ns
    metric_name      = each.value
    metric_value     = "$${${each.key}}"
    metric_unit      = "Milliseconds"
  }

  error_action {
    cloudwatch_logs {
      role_arn       = aws_iam_role.acks_rule.arn
      log_group_name = aws_cloudwatch_log_group.acks_rule_errors.name
    }
  }
}

# Commands and snapshots the Pi couldn't carry out for a reason that isn't
# the door's own rules: too old when they arrived, clock trouble, malformed,
# camera or upload failure. (refused / noop / paused are normal answers.)
resource "aws_iot_topic_rule" "failures" {
  name        = "garaged_failures"
  enabled     = true
  sql_version = "2016-03-23"
  sql         = "SELECT 1 AS n FROM '${var.topic_prefix}/acks' WHERE code = 'expired' OR code = 'future' OR code = 'invalid' OR code = 'camera_error' OR code = 'upload_failed'"

  cloudwatch_metric {
    role_arn         = aws_iam_role.acks_rule.arn
    metric_namespace = local.metric_ns
    metric_name      = "PiFailures"
    metric_value     = "1"
    metric_unit      = "Count"
  }

  error_action {
    cloudwatch_logs {
      role_arn       = aws_iam_role.acks_rule.arn
      log_group_name = aws_cloudwatch_log_group.acks_rule_errors.name
    }
  }
}

# -- Pi offline: IoT lifecycle events -> settings table --------------------------------------

# IoT Core publishes these itself when the Pi's connection opens or drops
# (a dead connection is noticed within ~45 s: keepalive 30 s). The alerts
# Lambda reads the latest one every 5 minutes (api/internal/api/link.go).
# Only a few a month, so their cost is nil.
resource "aws_iot_topic_rule" "presence" {
  name        = "garaged_presence"
  enabled     = true
  sql_version = "2016-03-23"
  sql         = "SELECT 'door-${local.door}#presence' AS k, eventType AS event, timestamp AS at_ms, disconnectReason AS reason FROM '$aws/events/presence/+/${var.thing_name}'"

  dynamodbv2 {
    role_arn = aws_iam_role.acks_rule.arn
    put_item {
      table_name = aws_dynamodb_table.settings.name
    }
  }

  error_action {
    cloudwatch_logs {
      role_arn       = aws_iam_role.acks_rule.arn
      log_group_name = aws_cloudwatch_log_group.acks_rule_errors.name
    }
  }
}

# -- alarms -> email ---------------------------------------------------------------------------

# Not KMS-encrypted on purpose: CloudWatch alarms can't publish to a topic
# encrypted with the AWS-managed SNS key, and a customer key is US$1/month.
# The messages hold only alarm names and numbers. (docs/security.md, accepted
# findings.)
resource "aws_sns_topic" "alarms" {
  name = "garaged-alarms"
}

resource "aws_sns_topic_policy" "alarms" {
  arn = aws_sns_topic.alarms.arn
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "CloudWatchAlarmsOnly"
      Effect    = "Allow"
      Principal = { Service = "cloudwatch.amazonaws.com" }
      Action    = "sns:Publish"
      Resource  = aws_sns_topic.alarms.arn
      Condition = { StringEquals = { "aws:SourceAccount" = data.aws_caller_identity.me.account_id } }
    }]
  })
}

resource "aws_sns_topic_subscription" "alarm_email" {
  count     = var.alarm_email == "" ? 0 : 1
  topic_arn = aws_sns_topic.alarms.arn
  protocol  = "email"
  endpoint  = var.alarm_email
}

locals {
  alarm_actions = [aws_sns_topic.alarms.arn]
  door_dim      = { Door = local.door }
}

# The alerts Lambda emits PiOnline every 5 minutes: 0 once the Pi has been
# disconnected 5 min (or silent 11). The push to the admins' phones comes from
# the Lambda itself; this is the email.
resource "aws_cloudwatch_metric_alarm" "pi_offline" {
  alarm_name          = "garaged-pi-offline"
  alarm_description   = "The garage Pi has been offline for over 5 minutes: the app and voice can't move the door. Wall button and remotes still work."
  namespace           = local.metric_ns
  metric_name         = "PiOnline"
  dimensions          = local.door_dim
  statistic           = "Minimum"
  period              = 300
  evaluation_periods  = 1
  comparison_operator = "LessThanThreshold"
  threshold           = 1
  treat_missing_data  = "notBreaching" # a missing run is the next alarm's job
  alarm_actions       = local.alarm_actions
  ok_actions          = local.alarm_actions
}

# The 5-minute check itself stopped (Scheduler, permissions, a bad deploy):
# then nothing above can fire.
resource "aws_cloudwatch_metric_alarm" "alerts_not_running" {
  alarm_name          = "garaged-checks-not-running"
  alarm_description   = "The 5-minute alerts Lambda hasn't run for 15 minutes: no open-too-long or offline alerts."
  namespace           = "AWS/Lambda"
  metric_name         = "Invocations"
  dimensions          = { FunctionName = aws_lambda_function.alerts.function_name }
  statistic           = "Sum"
  period              = 900
  evaluation_periods  = 1
  comparison_operator = "LessThanThreshold"
  threshold           = 1
  treat_missing_data  = "breaching"
  alarm_actions       = local.alarm_actions
}

resource "aws_cloudwatch_metric_alarm" "alerts_errors" {
  alarm_name          = "garaged-checks-failing"
  alarm_description   = "The alerts Lambda failed twice in a row (DynamoDB, the shadow, or push). See /aws/lambda/garaged-alerts."
  namespace           = "AWS/Lambda"
  metric_name         = "Errors"
  dimensions          = { FunctionName = aws_lambda_function.alerts.function_name }
  statistic           = "Sum"
  period              = 300
  evaluation_periods  = 2
  comparison_operator = "GreaterThanOrEqualToThreshold"
  threshold           = 1
  treat_missing_data  = "notBreaching"
  alarm_actions       = local.alarm_actions
}

resource "aws_cloudwatch_metric_alarm" "wifi_drops" {
  alarm_name          = "garaged-wifi-drops"
  alarm_description   = "The garage Pi's Wi-Fi dropped more than 3 times in 24 hours."
  namespace           = local.metric_ns
  metric_name         = "WifiDrops24h"
  dimensions          = local.door_dim
  statistic           = "Maximum"
  period              = 3600
  evaluation_periods  = 1
  comparison_operator = "GreaterThanThreshold"
  threshold           = 3
  treat_missing_data  = "notBreaching"
  alarm_actions       = local.alarm_actions
}

# The Pi 5 is specified down to 0 C ambient and runs ~20 C above it, so a
# CPU near 3 C means a very cold garage.
resource "aws_cloudwatch_metric_alarm" "pi_cold" {
  alarm_name          = "garaged-pi-cold"
  alarm_description   = "The garage Pi's CPU is near 0 C. Below 0 C ambient is outside its spec; consider moving it indoors."
  namespace           = local.metric_ns
  metric_name         = "CpuTempC"
  dimensions          = local.door_dim
  statistic           = "Minimum"
  period              = 900
  evaluation_periods  = 1
  comparison_operator = "LessThanThreshold"
  threshold           = 3
  treat_missing_data  = "notBreaching"
  alarm_actions       = local.alarm_actions
  ok_actions          = local.alarm_actions
}

resource "aws_cloudwatch_metric_alarm" "pi_failures" {
  alarm_name          = "garaged-pi-failures"
  alarm_description   = "The Pi dropped a command (too old on arrival, clock trouble, malformed) or a snapshot failed. Check garagectl log / journalctl -u garaged."
  namespace           = local.metric_ns
  metric_name         = "PiFailures"
  statistic           = "Sum"
  period              = 300
  evaluation_periods  = 1
  comparison_operator = "GreaterThanOrEqualToThreshold"
  threshold           = 1
  treat_missing_data  = "notBreaching"
  alarm_actions       = local.alarm_actions
}

resource "aws_cloudwatch_metric_alarm" "api_5xx" {
  alarm_name          = "garaged-api-errors"
  alarm_description   = "The API answered 5xx (store, IoT publish or Lambda failures). See /aws/lambda/garaged-api."
  namespace           = "AWS/ApiGateway"
  metric_name         = "5xx"
  dimensions          = { ApiId = aws_apigatewayv2_api.api.id }
  statistic           = "Sum"
  period              = 300
  evaluation_periods  = 1
  comparison_operator = "GreaterThanOrEqualToThreshold"
  threshold           = 2
  treat_missing_data  = "notBreaching"
  alarm_actions       = local.alarm_actions
}

# -- dashboard ---------------------------------------------------------------------------------

locals {
  hop_widgets = [
    for i, name in ["TapToMotionMs", "TapToRelayMs", "LambdaMs", "MqttMs", "PiMs", "MotionMs"] : {
      type   = "metric"
      x      = (i % 3) * 8
      y      = 1 + floor(i / 3) * 6
      width  = 8
      height = 6
      properties = {
        title   = name
        region  = var.region
        view    = "timeSeries"
        stacked = false
        period  = 86400
        metrics = [
          [local.metric_ns, name, { stat = "p50", label = "p50" }],
          [local.metric_ns, name, { stat = "p95", label = "p95" }],
          [local.metric_ns, name, { stat = "SampleCount", label = "presses", yAxis = "right" }],
        ]
        yAxis = { left = { min = 0, label = "ms" }, right = { min = 0, showUnits = false } }
      }
    }
  ]
  pi_widgets = [
    for i, w in [
      { title = "Pi online", metric = "PiOnline", stat = "Minimum" },
      { title = "CPU temperature (C)", metric = "CpuTempC", stat = "Average" },
      { title = "Wi-Fi signal (dBm)", metric = "WifiDbm", stat = "Average" },
      { title = "Wi-Fi drops in the last 24 h", metric = "WifiDrops24h", stat = "Maximum" },
      ] : {
      type   = "metric"
      x      = (i % 4) * 6
      y      = 14
      width  = 6
      height = 6
      properties = {
        title   = w.title
        region  = var.region
        view    = "timeSeries"
        period  = 300
        metrics = [[local.metric_ns, w.metric, "Door", local.door, { stat = w.stat }]]
      }
    }
  ]
}

resource "aws_cloudwatch_dashboard" "main" {
  dashboard_name = "garaged"
  dashboard_body = jsonencode({
    widgets = concat(
      [{
        type       = "text", x = 0, y = 0, width = 24, height = 1,
        properties = { markdown = "**Tap to door moving**, per hop, daily p50 / p95 (target: TapToMotionMs p95 < 1500 ms). Hops: docs/observability.md" }
      }],
      local.hop_widgets,
      [{
        type       = "text", x = 0, y = 13, width = 24, height = 1,
        properties = { markdown = "**The Pi** (from its 5-minute heartbeat)" }
      }],
      local.pi_widgets,
      [{
        type = "metric", x = 0, y = 20, width = 12, height = 6,
        properties = {
          title = "API requests and errors", region = var.region, view = "timeSeries", period = 3600, stat = "Sum"
          metrics = [
            ["AWS/ApiGateway", "Count", "ApiId", aws_apigatewayv2_api.api.id],
            ["AWS/ApiGateway", "4xx", "ApiId", aws_apigatewayv2_api.api.id],
            ["AWS/ApiGateway", "5xx", "ApiId", aws_apigatewayv2_api.api.id],
            [local.metric_ns, "PiFailures"],
          ]
        }
        }, {
        type = "metric", x = 12, y = 20, width = 12, height = 6,
        properties = {
          title = "API Lambda duration (ms)", region = var.region, view = "timeSeries", period = 3600
          metrics = [
            ["AWS/Lambda", "Duration", "FunctionName", aws_lambda_function.api.function_name, { stat = "p50", label = "p50" }],
            ["AWS/Lambda", "Duration", "FunctionName", aws_lambda_function.api.function_name, { stat = "p95", label = "p95" }],
          ]
        }
      }],
      # Two charts, not two axes on one: seconds and degrees don't share a scale.
      [{
        type       = "text", x = 0, y = 26, width = 24, height = 1,
        properties = { markdown = "**The door's travel time**, one point a day (UTC), brought to the baseline's temperature. Slower for weeks = wear: docs/maintenance.md" }
        }, {
        type = "metric", x = 0, y = 27, width = 12, height = 6,
        properties = {
          title = "Travel time (s)", region = var.region, view = "timeSeries", period = 86400, stat = "Average"
          metrics = [
            [local.metric_ns, "TravelUpS", "Door", local.door, { label = "opening" }],
            [local.metric_ns, "TravelDownS", "Door", local.door, { label = "closing" }],
          ]
        }
        }, {
        type = "metric", x = 12, y = 27, width = 12, height = 6,
        properties = {
          title   = "Outdoor temperature, daily mean (C)", region = var.region, view = "timeSeries", period = 86400, stat = "Average"
          metrics = [[local.metric_ns, "OutdoorC", "Door", local.door]]
        }
      }],
    )
  })
}

output "dashboard_url" {
  value = "https://${var.region}.console.aws.amazon.com/cloudwatch/home?region=${var.region}#dashboards/dashboard/garaged"
}
