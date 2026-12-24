# Cat alerts, session 16 (docs/vision.md). The Pi's night watch publishes one
# message per cat, photo included, on <prefix>/detections; an IoT rule hands
# it to the alerts Lambda, which stores the photo (snapshots bucket, 7 days)
# and the visit (events table), and notifies the people whose hours it is.
# Everyone's hours go the other way on the retained config topic (lan.tf).
# Cost: a few messages, Lambda runs and 60 KB photos a night. US$0.00.

variable "garage_tz" {
  description = "The garage's time zone: people's cat hours are in it. The Pi's must be the same."
  type        = string
  default     = "America/Toronto"
}

# The Pi may publish detections. Its own small policy, like moves (v2.tf): the
# main one (iot.tf) is at IoT Core's 2,048-character limit.
resource "aws_iot_policy" "door_detections" {
  name = "${var.thing_name}-device-detections"
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = "iot:Publish"
      Resource = "${local.arn}:topic/${var.topic_prefix}/detections"
    }]
  })
}

resource "aws_iot_policy_attachment" "door_detections" {
  policy = aws_iot_policy.door_detections.name
  target = aws_iot_certificate.door.arn
}

# No error_action, unlike the other rules: it would copy the message, photo
# and all, into CloudWatch Logs. AWS/IoT's Failure metric for the rule says
# if the Lambda can't be reached.
resource "aws_iot_topic_rule" "detections" {
  name        = "garaged_detections_to_alerts"
  enabled     = true
  sql_version = "2016-03-23"
  sql         = "SELECT *, 'detection' AS type FROM '${var.topic_prefix}/detections' WHERE startswith(id, 'd-')"

  lambda {
    function_arn = aws_lambda_function.alerts.arn
  }
}

resource "aws_lambda_permission" "detections" {
  statement_id   = "DetectionsRule"
  action         = "lambda:InvokeFunction"
  function_name  = aws_lambda_function.alerts.function_name
  principal      = "iot.amazonaws.com"
  source_arn     = aws_iot_topic_rule.detections.arn
  source_account = data.aws_caller_identity.me.account_id
}

resource "aws_iam_role_policy" "alerts_cats" {
  name = "garaged-alerts-cats"
  role = aws_iam_role.alerts.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        # Cat photos only: ids start with "d-" (snapshots' don't).
        Sid      = "CatPhotos"
        Effect   = "Allow"
        Action   = "s3:PutObject"
        Resource = "${aws_s3_bucket.snapshots.arn}/door-${local.door}/d-*"
      },
      {
        # Cats only, not the door's own events.
        Sid      = "CatEvents"
        Effect   = "Allow"
        Action   = "dynamodb:PutItem"
        Resource = aws_dynamodb_table.events.arn
        Condition = {
          "ForAllValues:StringEquals" = { "dynamodb:LeadingKeys" = ["${local.door}#cat"] }
        }
      },
    ]
  })
}
