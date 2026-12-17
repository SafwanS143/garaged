# Google Home: "Hey Google, close the garage" (docs/google-home.md).
#
# Google links each person's account with OAuth, using Cognito as the
# server through its own app client (with a secret, which Google keeps).
# Google then calls the API's /google/fulfillment with that client's access
# tokens. The Lambda accepts them there and nowhere else, and the app's
# tokens are refused there.
#
# Off until google_project_id is set: create the project in the Google Home
# Developer Console first, since its id is part of the redirect address.

variable "google_project_id" {
  type        = string
  default     = ""
  description = "Google Home Developer Console project id. Empty = Google Home off."

  validation {
    condition     = can(regex("^([a-z][a-z0-9-]{4,28}[a-z0-9])?$", var.google_project_id))
    error_message = "A Google Cloud project id: 6-30 lowercase letters, digits and hyphens, starting with a letter."
  }
}

variable "google_shown_as" {
  type        = string
  default     = ""
  description = "Optional name every Google Home command shows as, e.g. for a household sharing one link. Empty = the linked person's own name. The audit log still records the linked account."

  validation {
    condition     = can(regex("^[A-Za-z0-9 _.'-]{0,40}$", var.google_shown_as))
    error_message = "Up to 40 letters, digits, spaces and _ . ' - (what the Pi accepts in a source name)."
  }
}

locals {
  google_on = var.google_project_id != ""
}

resource "aws_cognito_user_pool_client" "google" {
  count        = local.google_on ? 1 : 0
  name         = "garaged-google-home"
  user_pool_id = aws_cognito_user_pool.family.id

  generate_secret                      = true
  allowed_oauth_flows_user_pool_client = true
  allowed_oauth_flows                  = ["code"]
  allowed_oauth_scopes                 = ["openid"]
  supported_identity_providers         = ["COGNITO"]
  callback_urls = [
    "https://oauth-redirect.googleusercontent.com/r/${var.google_project_id}",
    "https://oauth-redirect-sandbox.googleusercontent.com/r/${var.google_project_id}",
  ]
  explicit_auth_flows           = ["ALLOW_REFRESH_TOKEN_AUTH"]
  prevent_user_existence_errors = "ENABLED"
  enable_token_revocation       = true

  # Google expects a link that lasts; Cognito's longest is 10 years. Removing
  # a person disables them in Cognito, which ends the link at the next refresh.
  access_token_validity  = 60
  id_token_validity      = 60
  refresh_token_validity = 3650
  token_validity_units {
    access_token  = "minutes"
    id_token      = "minutes"
    refresh_token = "days"
  }
}

# Managed login (v2) shows nothing without a style for the client.
resource "aws_cognito_managed_login_branding" "google" {
  count                       = local.google_on ? 1 : 0
  user_pool_id                = aws_cognito_user_pool.family.id
  client_id                   = aws_cognito_user_pool_client.google[0].id
  use_cognito_provided_values = true
}

# What goes into the Developer Console's account linking and fulfillment
# fields. The secret: terraform output -raw google_client_secret
output "google_home" {
  value = local.google_on ? {
    client_id         = aws_cognito_user_pool_client.google[0].id
    authorization_url = "https://${local.auth_domain}/oauth2/authorize"
    token_url         = "https://${local.auth_domain}/oauth2/token"
    fulfillment_url   = "${aws_apigatewayv2_api.api.api_endpoint}/google/fulfillment"
  } : null
}

output "google_client_secret" {
  value     = local.google_on ? aws_cognito_user_pool_client.google[0].client_secret : null
  sensitive = true
}
