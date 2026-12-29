# The long-term history table, and the IoT rules that fill it: the Pi's WAN log
# (docs/v2.md) and the door's moves (docs/maintenance.md). Cost: the table holds
# a few hundred KB a year (one item per internet outage, one per door move)
# and each rule runs once per item. Both round to US$0.00 a month.

# Long-term records that the events table (90-day expiry) can't hold:
#   k = "door-1#wan",  t = outage start (unix ms): the Pi's WAN log (wan.py)
#   k = "door-1#move", t = arrival (unix ms): every move, with its travel time
# No expiry: maintenance needs seasons of history.
resource "aws_dynamodb_table" "history" {
  name                        = "garaged-history"
  billing_mode                = "PAY_PER_REQUEST"
  hash_key                    = "k"
  range_key                   = "t"
  deletion_protection_enabled = true

  attribute {
    name = "k"
    type = "S"
  }
  attribute {
    name = "t"
    type = "N"
  }

  point_in_time_recovery {
    enabled = true
  }
}

# The Pi publishes each internet outage once it's back online. Stored as is,
# keyed by when it started; a resend overwrites the same item.
resource "aws_iot_topic_rule" "wan" {
  name        = "garaged_wan_to_history"
  enabled     = true
  sql_version = "2016-03-23"
  sql         = "SELECT 'door-${local.door}#wan' AS k, floor(down_at * 1000) AS t, down_at, up_at, down_s, reason, pings, router_ok, wifi_drops, restarted, timestamp() AS logged_at FROM '${var.topic_prefix}/wan' WHERE NOT isUndefined(down_at)"

  dynamodbv2 {
    role_arn = aws_iam_role.acks_rule.arn
    put_item {
      table_name = aws_dynamodb_table.history.name
    }
  }

  error_action {
    cloudwatch_logs {
      role_arn       = aws_iam_role.acks_rule.arn
      log_group_name = aws_cloudwatch_log_group.acks_rule_errors.name
    }
  }
}

# Every move the door finishes (or gives up on), with the travel time of a
# full run. A resend overwrites the same item; the alerts Lambda adds the
# outdoor temperature later, and again if a resend dropped it.
resource "aws_iot_topic_rule" "moves" {
  name        = "garaged_moves_to_history"
  enabled     = true
  sql_version = "2016-03-23"
  sql         = "SELECT 'door-${local.door}#move' AS k, floor(at * 1000) AS t, dir, result, travel_s, source, cpu_c, version, timestamp() AS logged_at FROM '${var.topic_prefix}/moves' WHERE NOT isUndefined(at) AND NOT isUndefined(dir) AND NOT isUndefined(result)"

  dynamodbv2 {
    role_arn = aws_iam_role.acks_rule.arn
    put_item {
      table_name = aws_dynamodb_table.history.name
    }
  }

  error_action {
    cloudwatch_logs {
      role_arn       = aws_iam_role.acks_rule.arn
      log_group_name = aws_cloudwatch_log_group.acks_rule_errors.name
    }
  }
}

# The Pi may publish moves. Its own small policy: the main one (iot.tf) is at
# IoT Core's 2,048-character limit.
resource "aws_iot_policy" "door_moves" {
  name = "${var.thing_name}-device-moves"
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = "iot:Publish"
      Resource = "${local.arn}:topic/${var.topic_prefix}/moves"
    }]
  })
}

resource "aws_iot_policy_attachment" "door_moves" {
  policy = aws_iot_policy.door_moves.name
  target = aws_iot_certificate.door.arn
}
