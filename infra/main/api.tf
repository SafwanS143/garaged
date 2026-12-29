# The phone-facing API: API Gateway HTTP API -> one Go Lambda -> IoT Core.
#
#   POST /doors/{door}/commands        send open / close / stop / press
#   GET  /doors/{door}/status          door state from the shadow
#   GET  /doors/{door}/commands/{id}   one command and the Pi's ack
#   POST /doors/{door}/snapshots       ask the Pi for a photo (snapshots.tf)
#   GET  /doors/{door}/snapshots/{id}  pending, or a 60 s link to the photo
#
#   GET  /doors/{door}/events          the activity log
#   GET  /doors/{door}/detections/{id}/photo   a cat's photo (vision.tf)
#   GET|PUT /doors/{door}/settings     alert settings (PUT: admins; alerts.tf)
#   /push/...                          notifications on this phone (alerts.tf)
#   GET  /me, /admin/...               who you are; voice keys and people (admins)
#   PUT|DELETE /me/google-pin          your Google Home PIN
#   PUT  /me/cat-alerts                your cat alerts (vision.tf)
#   POST /google/fulfillment           Google Home (google.tf, docs/google-home.md)
#
# Auth is checked inside the Lambda: a per-device voice key, or a Cognito
# access token (cognito.tf). DynamoDB holds the voice keys (hashes only), the
# people, the audit log, the activity log and the rate-limit counters. IoT
# rules copy the Pi's acks into the audit log and its state changes into the
# activity log. Contract: docs/api.md.

locals {
  api_name = "garaged-api"
  # Which thing and topics each door number maps to. One door for now.
  door = "1"
}

# -- DynamoDB ---------------------------------------------------------------------------

resource "aws_dynamodb_table" "tokens" {
  name                        = "garaged-tokens"
  billing_mode                = "PAY_PER_REQUEST"
  hash_key                    = "hash" # SHA-256 of the token, hex; the token itself is never stored
  deletion_protection_enabled = true

  attribute {
    name = "hash"
    type = "S"
  }

  point_in_time_recovery {
    enabled = true
  }
}

resource "aws_dynamodb_table" "audit" {
  name                        = "garaged-audit"
  billing_mode                = "PAY_PER_REQUEST"
  hash_key                    = "id"   # command id
  range_key                   = "kind" # "cmd" (from the Lambda) or "ack" (from the Pi, via the IoT rule)
  deletion_protection_enabled = true

  attribute {
    name = "id"
    type = "S"
  }
  attribute {
    name = "kind"
    type = "S"
  }
  attribute {
    name = "door"
    type = "S"
  }
  attribute {
    name = "api_at"
    type = "N"
  }

  # The log for one door, newest first. Only "cmd" items have `door`, so acks
  # stay out of it.
  global_secondary_index {
    name            = "by_door"
    projection_type = "ALL"
    key_schema {
      attribute_name = "door"
      key_type       = "HASH"
    }
    key_schema {
      attribute_name = "api_at"
      key_type       = "RANGE"
    }
  }

  point_in_time_recovery {
    enabled = true
  }
}

# People who sign in to the PWA: name, role and status (active, restricted,
# removed), checked on every request. Cognito holds the sign-in itself.
resource "aws_dynamodb_table" "people" {
  name                        = "garaged-people"
  billing_mode                = "PAY_PER_REQUEST"
  hash_key                    = "sub" # the Cognito user id
  deletion_protection_enabled = true

  attribute {
    name = "sub"
    type = "S"
  }

  point_in_time_recovery {
    enabled = true
  }
}

# The activity log: one item per door state change, keyed by when the state
# began. The Pi re-reports every 5 minutes; those rewrite the same item.
resource "aws_dynamodb_table" "events" {
  name         = "garaged-events"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "door" # "1", or "1#cat" for the night watch's cats (vision.tf)
  range_key    = "since_ms"

  attribute {
    name = "door"
    type = "S"
  }
  attribute {
    name = "since_ms"
    type = "N"
  }

  ttl {
    attribute_name = "expires_at" # 90 days
    enabled        = true
  }
}

resource "aws_dynamodb_table" "limits" {
  name         = "garaged-limits"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "k" # "door-1#last" (cooldown) or "door-1#hour#<unix hour>" (hourly count)

  attribute {
    name = "k"
    type = "S"
  }

  ttl {
    attribute_name = "expires_at"
    enabled        = true
  }
}

# -- Lambda -----------------------------------------------------------------------------

data "archive_file" "api" {
  type        = "zip"
  source_file = "${path.module}/../../api/build/bootstrap" # scripts/api-build.sh
  output_path = "${path.module}/../../api/build/lambda.zip"
  # Windows has no execute bit to copy; the runtime needs one.
  output_file_mode = "0755"
}

resource "aws_cloudwatch_log_group" "api_lambda" {
  name              = "/aws/lambda/${local.api_name}"
  retention_in_days = 14
}

resource "aws_iam_role" "api" {
  name = local.api_name
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "lambda.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

# Least privilege: exactly the calls the Lambda makes, on exactly its tables,
# its one topic and its one thing.
resource "aws_iam_role_policy" "api" {
  name = local.api_name
  role = aws_iam_role.api.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "Logs"
        Effect   = "Allow"
        Action   = ["logs:CreateLogStream", "logs:PutLogEvents"]
        Resource = "${aws_cloudwatch_log_group.api_lambda.arn}:*"
      },
      {
        Sid      = "Tokens"
        Effect   = "Allow"
        Action   = ["dynamodb:GetItem", "dynamodb:UpdateItem", "dynamodb:PutItem", "dynamodb:Scan"]
        Resource = aws_dynamodb_table.tokens.arn
      },
      {
        Sid      = "People"
        Effect   = "Allow"
        Action   = ["dynamodb:GetItem", "dynamodb:UpdateItem", "dynamodb:PutItem", "dynamodb:Scan"]
        Resource = aws_dynamodb_table.people.arn
      },
      {
        Sid      = "Events"
        Effect   = "Allow"
        Action   = "dynamodb:Query"
        Resource = aws_dynamodb_table.events.arn
      },
      {
        Sid      = "Audit"
        Effect   = "Allow"
        Action   = ["dynamodb:PutItem", "dynamodb:UpdateItem", "dynamodb:Query"]
        Resource = [aws_dynamodb_table.audit.arn, "${aws_dynamodb_table.audit.arn}/index/by_door"]
      },
      {
        # Invite and remove people (admin routes only). Delete: a removed person
        # who is invited again gets a fresh account.
        Sid    = "PeopleDirectory"
        Effect = "Allow"
        Action = [
          "cognito-idp:AdminCreateUser", "cognito-idp:AdminAddUserToGroup", "cognito-idp:ListUsers",
          "cognito-idp:AdminUserGlobalSignOut", "cognito-idp:AdminDisableUser", "cognito-idp:AdminDeleteUser",
        ]
        Resource = aws_cognito_user_pool.family.arn
      },
      {
        Sid      = "Settings"
        Effect   = "Allow"
        Action   = ["dynamodb:GetItem", "dynamodb:UpdateItem"]
        Resource = aws_dynamodb_table.settings.arn
      },
      {
        # The maintenance trend: moves only, not the WAN log.
        Sid      = "Moves"
        Effect   = "Allow"
        Action   = "dynamodb:Query"
        Resource = aws_dynamodb_table.history.arn
        Condition = {
          "ForAllValues:StringEquals" = { "dynamodb:LeadingKeys" = ["door-${local.door}#move"] }
        }
      },
      {
        # Each person's own subscriptions (the key is their sub).
        Sid      = "PushSubscriptions"
        Effect   = "Allow"
        Action   = ["dynamodb:Query", "dynamodb:PutItem", "dynamodb:DeleteItem"]
        Resource = aws_dynamodb_table.push.arn
      },
      {
        # The VAPID key, for the public half and test notifications.
        Sid      = "VAPIDKey"
        Effect   = "Allow"
        Action   = "ssm:GetParameter"
        Resource = local.vapid_param_arn
      },
      {
        Sid      = "RateLimits"
        Effect   = "Allow"
        Action   = ["dynamodb:UpdateItem"]
        Resource = aws_dynamodb_table.limits.arn
      },
      {
        Sid      = "SendCommands"
        Effect   = "Allow"
        Action   = "iot:Publish"
        Resource = [for t in ["commands", "snapshots", "live"] : "${local.arn}:topic/${var.topic_prefix}/${t}"]
      },
      {
        # Live video: sign a viewer's URL for the door's channel and fetch its
        # TURN servers. The phone connects as this role, viewer only.
        Sid    = "LiveViewer"
        Effect = "Allow"
        Action = [
          "kinesisvideo:GetSignalingChannelEndpoint", "kinesisvideo:GetIceServerConfig",
          "kinesisvideo:ConnectAsViewer",
        ]
        Resource = local.live_channel_arn
      },
      {
        # Only to sign URLs: the Pi's PUT and the phone's GET run as this role.
        Sid      = "Snapshots"
        Effect   = "Allow"
        Action   = ["s3:PutObject", "s3:GetObject"]
        Resource = "${aws_s3_bucket.snapshots.arn}/door-${local.door}/*"
      },
      {
        Sid      = "ReadShadow"
        Effect   = "Allow"
        Action   = "iot:GetThingShadow"
        Resource = aws_iot_thing.door.arn
      },
    ]
  })
}

resource "aws_lambda_function" "api" {
  function_name    = local.api_name
  role             = aws_iam_role.api.arn
  runtime          = "provided.al2023"
  architectures    = ["arm64"]
  handler          = "bootstrap"
  filename         = data.archive_file.api.output_path
  source_code_hash = data.archive_file.api.output_base64sha256
  memory_size      = 256 # more memory is more CPU: a faster cold start, still pennies
  timeout          = 10

  environment {
    variables = merge({
      DOOR            = local.door
      THING_NAME      = aws_iot_thing.door.name
      TOPIC_PREFIX    = var.topic_prefix
      IOT_ENDPOINT    = data.aws_iot_endpoint.data.endpoint_address
      TOKENS_TABLE    = aws_dynamodb_table.tokens.name
      AUDIT_TABLE     = aws_dynamodb_table.audit.name
      LIMITS_TABLE    = aws_dynamodb_table.limits.name
      SNAPSHOT_BUCKET = aws_s3_bucket.snapshots.bucket
      PEOPLE_TABLE    = aws_dynamodb_table.people.name
      EVENTS_TABLE    = aws_dynamodb_table.events.name
      USER_POOL_ID    = aws_cognito_user_pool.family.id
      APP_CLIENT_ID   = aws_cognito_user_pool_client.pwa.id
      LIVE_CHANNEL    = local.live_channel_arn
      SETTINGS_TABLE  = aws_dynamodb_table.settings.name
      PUSH_TABLE      = aws_dynamodb_table.push.name
      HISTORY_TABLE   = aws_dynamodb_table.history.name
      VAPID_KEY_PARAM = var.vapid_key_param
      VAPID_SUBJECT   = var.vapid_subject
      # The lowest alert time an admin may set (alerts.tf).
      OPEN_ALERT_FLOOR_MIN = tostring(var.open_alert_floor_min)
      # Home access (lan.tf): the LAN passkeys' relying party, the app's host.
      LAN_RP_ID = local.lan_rp_id
      }, local.google_on ? {
      # Google Home's access tokens are accepted only from this client (google.tf).
      GOOGLE_CLIENT_ID = aws_cognito_user_pool_client.google[0].id
      GOOGLE_SHOWN_AS  = var.google_shown_as
    } : {})
  }

  logging_config {
    log_format = "Text" # the function writes its own JSON lines
    log_group  = aws_cloudwatch_log_group.api_lambda.name
  }

  depends_on = [aws_iam_role_policy.api]
}

# -- API Gateway --------------------------------------------------------------------------

resource "aws_apigatewayv2_api" "api" {
  name          = local.api_name
  protocol_type = "HTTP"
  # No CORS: the PWA reaches the API through its own CloudFront origin
  # (web.tf), and shortcuts and curl don't use CORS.
}

resource "aws_apigatewayv2_integration" "api" {
  api_id                 = aws_apigatewayv2_api.api.id
  integration_type       = "AWS_PROXY"
  integration_uri        = aws_lambda_function.api.invoke_arn
  payload_format_version = "2.0"
  timeout_milliseconds   = 10000
}

resource "aws_apigatewayv2_route" "api" {
  for_each = toset([
    "POST /doors/{door}/commands",
    "GET /doors/{door}/status",
    "GET /doors/{door}/commands/{id}",
    "POST /doors/{door}/snapshots",
    "GET /doors/{door}/snapshots/{id}",
    "POST /doors/{door}/live",
    "GET /doors/{door}/events",
    "GET /doors/{door}/detections/{id}/photo",
    "GET /doors/{door}/settings",
    "PUT /doors/{door}/settings",
    "GET /doors/{door}/health/travel",
    "POST /doors/{door}/health/travel/baseline",
    "GET /push/key",
    "POST /push/subscriptions",
    "DELETE /push/subscriptions/{id}",
    "POST /push/test",
    "GET /me",
    "PUT /me/google-pin",
    "DELETE /me/google-pin",
    "POST /me/lan-keys",
    "DELETE /me/lan-keys/{id}",
    "PUT /me/cat-alerts",
    "POST /google/fulfillment",
    "GET /admin/keys",
    "POST /admin/keys",
    "POST /admin/keys/{id}/{action}",
    "GET /admin/people",
    "POST /admin/people",
    "POST /admin/people/{id}/{action}",
    "DELETE /admin/people/{id}/lan-keys/{key}",
  ])
  api_id    = aws_apigatewayv2_api.api.id
  route_key = each.value
  target    = "integrations/${aws_apigatewayv2_integration.api.id}"
}

resource "aws_cloudwatch_log_group" "api_access" {
  name              = "/aws/apigateway/${local.api_name}"
  retention_in_days = 14
}

resource "aws_apigatewayv2_stage" "default" {
  api_id      = aws_apigatewayv2_api.api.id
  name        = "$default"
  auto_deploy = true

  # A ceiling for the whole API, well above what a family needs. The real
  # per-door limit (1 / 3 s, 20 / hour) is in the Lambda.
  default_route_settings {
    throttling_burst_limit = 10
    throttling_rate_limit  = 5
  }

  access_log_settings {
    destination_arn = aws_cloudwatch_log_group.api_access.arn
    format = jsonencode({
      requestId        = "$context.requestId"
      time             = "$context.requestTimeEpoch"
      ip               = "$context.identity.sourceIp"
      route            = "$context.routeKey"
      status           = "$context.status"
      latencyMs        = "$context.responseLatency"
      integrationMs    = "$context.integration.latency"
      integrationError = "$context.integrationErrorMessage"
      userAgent        = "$context.identity.userAgent"
    })
  }
}

resource "aws_lambda_permission" "api" {
  statement_id  = "apigateway"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.api.function_name
  principal     = "apigateway.amazonaws.com"
  source_arn    = "${aws_apigatewayv2_api.api.execution_arn}/*/*/*"
}

# -- Pi acks -> audit log -------------------------------------------------------------------

# Each ack lands next to its command as {id, kind: "ack", ok, code, message,
# state, received_at, done_at}, plus bytes, capture_ms and upload_ms for a
# snapshot, and motion_check and motion_check_ms for a press the Pi checked
# with the camera (fields a message doesn't have are left out). Acks without an
# id (unreadable commands) are skipped. The Pi's policy is unchanged: it already publishes to acks.
resource "aws_iot_topic_rule" "acks" {
  name        = "garaged_acks_to_audit"
  enabled     = true
  sql_version = "2016-03-23"
  sql         = "SELECT id, 'ack' AS kind, ok, code, message, state, received_at, done_at, bytes, capture_ms, upload_ms, motion_check, motion_check_ms, timestamp() AS logged_at FROM '${var.topic_prefix}/acks' WHERE NOT isNull(id) AND NOT isUndefined(id)"

  dynamodbv2 {
    role_arn = aws_iam_role.acks_rule.arn
    put_item {
      table_name = aws_dynamodb_table.audit.name
    }
  }

  error_action {
    cloudwatch_logs {
      role_arn       = aws_iam_role.acks_rule.arn
      log_group_name = aws_cloudwatch_log_group.acks_rule_errors.name
    }
  }
}

resource "aws_cloudwatch_log_group" "acks_rule_errors" {
  name              = "/garaged/iot-rule-errors"
  retention_in_days = 14
}

resource "aws_iam_role" "acks_rule" {
  name = "garaged-acks-rule"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "iot.amazonaws.com" }
      Action    = "sts:AssumeRole"
      Condition = { StringEquals = { "aws:SourceAccount" = data.aws_caller_identity.me.account_id } }
    }]
  })
}

resource "aws_iam_role_policy" "acks_rule" {
  name = "garaged-acks-rule"
  role = aws_iam_role.acks_rule.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = "dynamodb:PutItem"
        Resource = [aws_dynamodb_table.audit.arn, aws_dynamodb_table.events.arn]
      },
      {
        # garaged_wan_to_history and garaged_moves_to_history (history.tf): only
        # the WAN log's and the moves' items.
        Effect   = "Allow"
        Action   = "dynamodb:PutItem"
        Resource = aws_dynamodb_table.history.arn
        Condition = {
          "ForAllValues:StringEquals" = { "dynamodb:LeadingKeys" = ["door-${local.door}#wan", "door-${local.door}#move"] }
        }
      },
      {
        # garaged_presence: only the "door-<n>#presence" item, never settings.
        Effect   = "Allow"
        Action   = "dynamodb:PutItem"
        Resource = aws_dynamodb_table.settings.arn
        Condition = {
          "ForAllValues:StringEquals" = { "dynamodb:LeadingKeys" = ["door-${local.door}#presence"] }
        }
      },
      {
        # The latency and failure metrics (observability.tf).
        Effect    = "Allow"
        Action    = "cloudwatch:PutMetricData"
        Resource  = "*" # PutMetricData has no resource ARNs; limited by namespace instead
        Condition = { StringEquals = { "cloudwatch:namespace" = "garaged" } }
      },
      {
        Effect   = "Allow"
        Action   = ["logs:CreateLogStream", "logs:PutLogEvents", "logs:DescribeLogStreams"]
        Resource = "${aws_cloudwatch_log_group.acks_rule_errors.arn}:*"
      },
    ]
  })
}

# -- Pi state changes -> activity log ------------------------------------------------------

# Every accepted shadow update carries the full reported state. Keyed by
# state_since, so the 5-minute heartbeats rewrite the same item and only a
# real change adds one. Kept 90 days.
resource "aws_iot_topic_rule" "events" {
  name        = "garaged_state_to_events"
  enabled     = true
  sql_version = "2016-03-23"
  sql         = "SELECT '${local.door}' AS door, floor(state.reported.state_since * 1000) AS since_ms, state.reported.state AS state, state.reported.source AS source, state.reported.reason AS reason, floor(timestamp() / 1000) + 7776000 AS expires_at FROM '$aws/things/${var.thing_name}/shadow/update/accepted' WHERE NOT isUndefined(state.reported.state) AND NOT isUndefined(state.reported.state_since)"

  dynamodbv2 {
    role_arn = aws_iam_role.acks_rule.arn
    put_item {
      table_name = aws_dynamodb_table.events.name
    }
  }

  error_action {
    cloudwatch_logs {
      role_arn       = aws_iam_role.acks_rule.arn
      log_group_name = aws_cloudwatch_log_group.acks_rule_errors.name
    }
  }
}
