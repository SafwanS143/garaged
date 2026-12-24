# Push notifications and the open-too-long alert (session 9).
#
#   garaged-settings  the door's alert settings, and the last alert sent
#   garaged-push      one Web Push subscription per person per browser
#   garaged-alerts    a Lambda EventBridge Scheduler runs every 5 minutes:
#                     reads the shadow, and pushes to every phone when the door
#                     has been open too long (api/internal/api/alerts.go).
#                     Cat sightings reach it too, from vision.tf's rule.
#
# The VAPID private key that signs every push is a SecureString in SSM,
# made by `go run ./cmd/vapid` (in api/) before the first apply. Terraform
# only grants read access to it by name, so the key is never in the repo,
# a tfvars file or the Terraform state.

variable "vapid_key_param" {
  type        = string
  default     = "/garaged/vapid-private-key"
  description = "SSM SecureString holding the Web Push VAPID private key (api/cmd/vapid writes it)."
}

variable "vapid_subject" {
  type        = string
  default     = "https://github.com/SafwanS143/garaged"
  description = "VAPID contact the push services see: an https: or mailto: URL."
}

variable "open_alert_floor_min" {
  type        = number
  default     = 15
  description = "Lowest open_alert_min an admin may set. Lower it (e.g. -var open_alert_floor_min=2) only to test the alert, then apply again without it."
  validation {
    condition     = var.open_alert_floor_min >= 1 && var.open_alert_floor_min <= 15
    error_message = "open_alert_floor_min must be 1-15."
  }
}

# Open-Meteo is asked for the outdoor temperature here once a day
# (docs/maintenance.md). The city, not the house.
variable "weather_lat" {
  type        = number
  default     = 43.47
  description = "Latitude for outdoor temperatures, to 2 decimals (Waterloo, ON)."
}

variable "weather_lon" {
  type        = number
  default     = -80.52
  description = "Longitude for outdoor temperatures, to 2 decimals (Waterloo, ON)."
}

locals {
  alerts_name     = "garaged-alerts"
  vapid_param_arn = "arn:aws:ssm:${var.region}:${data.aws_caller_identity.me.account_id}:parameter${var.vapid_key_param}"
}

# -- tables -------------------------------------------------------------------------------

resource "aws_dynamodb_table" "settings" {
  name                        = "garaged-settings"
  billing_mode                = "PAY_PER_REQUEST"
  hash_key                    = "k" # "door-1" (settings), "door-1#alert" (last alert sent), "door-1#cat"...
  deletion_protection_enabled = true

  attribute {
    name = "k"
    type = "S"
  }

  point_in_time_recovery {
    enabled = true
  }
}

resource "aws_dynamodb_table" "push" {
  name         = "garaged-push"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "sub" # the person (Cognito sub)
  range_key    = "id"  # SHA-256 of the endpoint, 32 hex characters
  # No deletion protection or backups: losing it only means everyone taps
  # "Door alerts" again.

  attribute {
    name = "sub"
    type = "S"
  }
  attribute {
    name = "id"
    type = "S"
  }
}

# -- the alerts Lambda ------------------------------------------------------------------------

data "archive_file" "alerts" {
  type             = "zip"
  source_file      = "${path.module}/../../api/build/alerts/bootstrap" # scripts/api-build.sh
  output_path      = "${path.module}/../../api/build/alerts.zip"
  output_file_mode = "0755"
}

resource "aws_cloudwatch_log_group" "alerts" {
  name              = "/aws/lambda/${local.alerts_name}"
  retention_in_days = 14
}

resource "aws_iam_role" "alerts" {
  name = local.alerts_name
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "lambda.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

# Least privilege: read the shadow, settings and people; claim alerts; read
# and prune subscriptions; read the VAPID key. It can't publish to the door.
resource "aws_iam_role_policy" "alerts" {
  name = local.alerts_name
  role = aws_iam_role.alerts.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "Logs"
        Effect   = "Allow"
        Action   = ["logs:CreateLogStream", "logs:PutLogEvents"]
        Resource = "${aws_cloudwatch_log_group.alerts.arn}:*"
      },
      {
        Sid      = "ReadShadow"
        Effect   = "Allow"
        Action   = "iot:GetThingShadow"
        Resource = aws_iot_thing.door.arn
      },
      {
        Sid      = "SettingsAndAlertState"
        Effect   = "Allow"
        Action   = ["dynamodb:GetItem", "dynamodb:PutItem", "dynamodb:UpdateItem"]
        Resource = aws_dynamodb_table.settings.arn
      },
      {
        # The daily maintenance check: read the moves, add the outdoor
        # temperature to each.
        Sid      = "Moves"
        Effect   = "Allow"
        Action   = ["dynamodb:Query", "dynamodb:UpdateItem"]
        Resource = aws_dynamodb_table.history.arn
        Condition = {
          "ForAllValues:StringEquals" = { "dynamodb:LeadingKeys" = ["door-${local.door}#move"] }
        }
      },
      {
        # The email when the door has slowed down.
        Sid      = "MaintenanceEmail"
        Effect   = "Allow"
        Action   = "sns:Publish"
        Resource = aws_sns_topic.alarms.arn
      },
      {
        Sid      = "Subscriptions"
        Effect   = "Allow"
        Action   = ["dynamodb:Scan", "dynamodb:DeleteItem"]
        Resource = aws_dynamodb_table.push.arn
      },
      {
        Sid      = "WhoHasAccess"
        Effect   = "Allow"
        Action   = "dynamodb:Scan"
        Resource = aws_dynamodb_table.people.arn
      },
      {
        # Decrypted with the account's aws/ssm key, whose key policy allows
        # it for callers going through SSM: no kms:Decrypt grant needed.
        Sid      = "VAPIDKey"
        Effect   = "Allow"
        Action   = "ssm:GetParameter"
        Resource = local.vapid_param_arn
      },
    ]
  })
}

resource "aws_lambda_function" "alerts" {
  function_name    = local.alerts_name
  role             = aws_iam_role.alerts.arn
  runtime          = "provided.al2023"
  architectures    = ["arm64"]
  handler          = "bootstrap"
  filename         = data.archive_file.alerts.output_path
  source_code_hash = data.archive_file.alerts.output_base64sha256
  memory_size      = 128
  timeout          = 30

  environment {
    variables = {
      DOOR                 = local.door
      THING_NAME           = aws_iot_thing.door.name
      IOT_ENDPOINT         = data.aws_iot_endpoint.data.endpoint_address
      PEOPLE_TABLE         = aws_dynamodb_table.people.name
      EVENTS_TABLE         = aws_dynamodb_table.events.name
      SNAPSHOT_BUCKET      = aws_s3_bucket.snapshots.bucket
      SETTINGS_TABLE       = aws_dynamodb_table.settings.name
      PUSH_TABLE           = aws_dynamodb_table.push.name
      HISTORY_TABLE        = aws_dynamodb_table.history.name
      WEATHER_LAT          = tostring(var.weather_lat)
      WEATHER_LON          = tostring(var.weather_lon)
      GARAGE_TZ            = var.garage_tz
      ALARM_TOPIC          = aws_sns_topic.alarms.arn
      VAPID_KEY_PARAM      = var.vapid_key_param
      VAPID_SUBJECT        = var.vapid_subject
      OPEN_ALERT_FLOOR_MIN = tostring(var.open_alert_floor_min)
      # Home access (lan.tf): the daily allow-list publish.
      TOPIC_PREFIX = var.topic_prefix
      LAN_RP_ID    = local.lan_rp_id
    }
  }

  logging_config {
    log_format = "Text" # the function writes its own JSON lines
    log_group  = aws_cloudwatch_log_group.alerts.name
  }

  depends_on = [aws_iam_role_policy.alerts]
}

# A failed run isn't retried: the next one, 5 minutes later, is the retry
# (and the DynamoDB claim makes a repeat harmless anyway).
resource "aws_lambda_function_event_invoke_config" "alerts" {
  function_name                = aws_lambda_function.alerts.function_name
  maximum_retry_attempts       = 0
  maximum_event_age_in_seconds = 240
}

# -- every 5 minutes ---------------------------------------------------------------------------

resource "aws_iam_role" "alerts_schedule" {
  name = "${local.alerts_name}-schedule"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "scheduler.amazonaws.com" }
      Action    = "sts:AssumeRole"
      Condition = { StringEquals = { "aws:SourceAccount" = data.aws_caller_identity.me.account_id } }
    }]
  })
}

resource "aws_iam_role_policy" "alerts_schedule" {
  name = "${local.alerts_name}-schedule"
  role = aws_iam_role.alerts_schedule.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = "lambda:InvokeFunction"
      Resource = aws_lambda_function.alerts.arn
    }]
  })
}

resource "aws_scheduler_schedule" "alerts" {
  name                = local.alerts_name
  description         = "Open-too-long check for the garage door"
  schedule_expression = "rate(5 minutes)"

  flexible_time_window {
    mode = "OFF"
  }

  target {
    arn      = aws_lambda_function.alerts.arn
    role_arn = aws_iam_role.alerts_schedule.arn
    retry_policy {
      maximum_retry_attempts       = 2
      maximum_event_age_in_seconds = 240
    }
  }
}
