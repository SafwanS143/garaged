# Home access, session 14 (docs/lan.md): the app over home Wi-Fi when the
# internet or AWS is down, straight to the Pi (garaged-lan). What the cloud
# does for it:
#   - publishes the allow-list (people, status, LAN public keys) retained on
#     <prefix>/config: the API Lambda on every change, the alerts Lambda
#     daily. The Pi may subscribe there, never publish (iot.tf).
#   - stores the LAN commands the Pi uploads on <prefix>/audit once it's
#     back online, in the audit table, so Activity shows them.
# Cost: a retained publish is billed as one more message (no storage-time
# charge), about 40 a month; the rules run once per LAN tap. US$0.00.

locals {
  # The app's host name: the LAN passkeys' relying party (web.tf).
  lan_rp_id    = aws_cloudfront_distribution.web.domain_name
  config_topic = "${local.arn}:topic/${var.topic_prefix}/config"
}

# The Pi's side, as a second policy on its certificate: the main one
# (iot.tf) is at IoT Core's 2,048-character limit. Subscribe and receive the
# allow-list, never publish it; publish LAN commands for the audit log.
resource "aws_iot_policy" "door_lan" {
  name = "${var.thing_name}-device-lan"
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = "iot:Subscribe"
        Resource = "${local.arn}:topicfilter/${var.topic_prefix}/config"
      },
      {
        Effect   = "Allow"
        Action   = "iot:Receive"
        Resource = local.config_topic
      },
      {
        Effect   = "Allow"
        Action   = "iot:Publish"
        Resource = "${local.arn}:topic/${var.topic_prefix}/audit"
      },
    ]
  })
}

resource "aws_iot_policy_attachment" "door_lan" {
  policy = aws_iot_policy.door_lan.name
  target = aws_iot_certificate.door.arn
}

# The API and alerts Lambdas may publish the list, retained.
resource "aws_iam_role_policy" "api_lan" {
  name = "${local.api_name}-lan"
  role = aws_iam_role.api.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid      = "PublishAllowList"
      Effect   = "Allow"
      Action   = ["iot:Publish", "iot:RetainPublish"]
      Resource = local.config_topic
    }]
  })
}

resource "aws_iam_role_policy" "alerts_lan" {
  name = "garaged-alerts-lan"
  role = aws_iam_role.alerts.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid      = "PublishAllowList"
      Effect   = "Allow"
      Action   = ["iot:Publish", "iot:RetainPublish"]
      Resource = local.config_topic
    }]
  })
}

# -- LAN commands -> the audit table ----------------------------------------------------

# Its own role, which can only write audit items whose id starts with "h-"
# (the Pi's ids for LAN commands): whatever the Pi sends, it can't touch a
# cloud command's record.
resource "aws_iam_role" "lan_audit_rule" {
  name = "garaged-lan-audit-rule"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "iot.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role_policy" "lan_audit_rule" {
  name = "garaged-lan-audit-rule"
  role = aws_iam_role.lan_audit_rule.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = "dynamodb:PutItem"
        Resource = aws_dynamodb_table.audit.arn
        Condition = {
          "ForAllValues:StringLike" = { "dynamodb:LeadingKeys" = ["h-*"] }
        }
      },
      {
        Effect   = "Allow"
        Action   = ["logs:CreateLogStream", "logs:PutLogEvents", "logs:DescribeLogStreams"]
        Resource = "${aws_cloudwatch_log_group.acks_rule_errors.arn}:*"
      },
    ]
  })
}

# One message per LAN command (device/garaged/lan.py), two audit items, like
# a cloud command: "cmd" (in the by_door index, so Activity shows it) and
# "ack" (the Pi's answer). Both keyed by the command id: a resend after a
# dropped connection rewrites the same items.
resource "aws_iot_topic_rule" "lan_audit_cmd" {
  name        = "garaged_lan_audit_cmd"
  enabled     = true
  sql_version = "2016-03-23"
  sql         = "SELECT id, 'cmd' AS kind, '${local.door}' AS door, intent, 'sent' AS outcome, person AS token_id, actor, actor AS owner, source, 'lan' AS via, floor(api_at * 1000) AS api_at, floor(api_at * 1000) AS issued_at, code, ok, approx, timestamp() AS logged_at FROM '${var.topic_prefix}/audit' WHERE startswith(id, 'h-') AND NOT isUndefined(api_at) AND NOT isUndefined(intent)"

  dynamodbv2 {
    role_arn = aws_iam_role.lan_audit_rule.arn
    put_item {
      table_name = aws_dynamodb_table.audit.name
    }
  }

  error_action {
    cloudwatch_logs {
      role_arn       = aws_iam_role.lan_audit_rule.arn
      log_group_name = aws_cloudwatch_log_group.acks_rule_errors.name
    }
  }
}

resource "aws_iot_topic_rule" "lan_audit_ack" {
  name        = "garaged_lan_audit_ack"
  enabled     = true
  sql_version = "2016-03-23"
  sql         = "SELECT id, 'ack' AS kind, ok, code, message, state, received_at, done_at, approx, timestamp() AS logged_at FROM '${var.topic_prefix}/audit' WHERE startswith(id, 'h-') AND NOT isUndefined(code)"

  dynamodbv2 {
    role_arn = aws_iam_role.lan_audit_rule.arn
    put_item {
      table_name = aws_dynamodb_table.audit.name
    }
  }

  error_action {
    cloudwatch_logs {
      role_arn       = aws_iam_role.lan_audit_rule.arn
      log_group_name = aws_cloudwatch_log_group.acks_rule_errors.name
    }
  }
}
