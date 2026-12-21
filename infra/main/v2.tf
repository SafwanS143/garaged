# v2 (docs/v2.md), session 13: the long-term history table and the Pi's WAN
# log. Cost: the table holds a few KB a year (one item per internet outage
# now, one per door move from session 15); the rule runs once per outage.
# Both round to US$0.00 a month.

# Long-term records that the events table (90-day expiry) can't hold:
#   k = "door-1#wan",  t = outage start (unix ms): the Pi's WAN log (wan.py)
#   k = "door-1#move", t = arrival (unix ms): travel times (session 15)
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
