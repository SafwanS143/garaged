# Family sign-in for the PWA: a Cognito user pool with managed login.
#
# Invite-only (no self sign-up). An admin invites someone from the app's
# Settings, or with scripts/people.py; Cognito emails them a temporary
# password. They sign in once with it, set their own, and add a passkey on
# their phone. After that they sign in with Face ID / fingerprint.
#
# Two groups: garage-operators (everyone: open, close, status) and
# garage-admins (also: voice keys, people, settings). The API Lambda checks
# every access token itself and reads cognito:groups; it also checks the
# people table on every request, so Restrict and Remove apply at once.

variable "auth_domain_prefix" {
  type        = string
  default     = "garaged-home"
  description = "Managed login lives at <prefix>.auth.<region>.amazoncognito.com. Must be unique in the region."
}

locals {
  auth_domain = "${var.auth_domain_prefix}.auth.${var.region}.amazoncognito.com"
  # The PWA's address (CloudFront, web.tf), and the Vite dev server for local work.
  app_origins = ["https://${aws_cloudfront_distribution.web.domain_name}", "http://localhost:5173"]
}

resource "aws_cognito_user_pool" "family" {
  name                = "garaged-family"
  user_pool_tier      = "ESSENTIALS" # passkeys and managed login
  deletion_protection = "ACTIVE"

  username_attributes      = ["email"]
  auto_verified_attributes = ["email"]
  mfa_configuration        = "OFF" # a passkey is already two factors (the phone + Face ID)

  # Passkeys, plus a password for the very first sign-in (Cognito requires
  # PASSWORD among the allowed factors).
  sign_in_policy {
    allowed_first_auth_factors = ["PASSWORD", "WEB_AUTHN"]
  }
  # No relying_party_id: Cognito then binds passkeys to the pool's managed
  # login domain (local.auth_domain). Naming it here fails, because the
  # domain is created after the pool.
  web_authn_configuration {
    user_verification = "required"
  }

  password_policy {
    minimum_length                   = 12
    require_lowercase                = false
    require_uppercase                = false
    require_numbers                  = false
    require_symbols                  = false
    temporary_password_validity_days = 7
  }

  admin_create_user_config {
    allow_admin_create_user_only = true
    invite_message_template {
      email_subject = "Your garage door app account"
      email_message = "You've been added to the garage door app. Open https://${aws_cloudfront_distribution.web.domain_name} on your phone and sign in with {username} and this temporary password: {####} . It works for 7 days. You'll choose your own password, then add a passkey so next time it's just Face ID or your fingerprint."
      sms_message   = "Garage app: {username} / {####}"
    }
  }

  account_recovery_setting {
    recovery_mechanism {
      name     = "verified_email"
      priority = 1
    }
  }
}

resource "aws_cognito_user_group" "operators" {
  name         = "garage-operators"
  user_pool_id = aws_cognito_user_pool.family.id
  description  = "Family: open, close, see status and the camera."
}

resource "aws_cognito_user_group" "admins" {
  name         = "garage-admins"
  user_pool_id = aws_cognito_user_pool.family.id
  precedence   = 1
  description  = "Also voice keys, people and settings. Checked by the API Lambda."
}

resource "aws_cognito_user_pool_domain" "family" {
  domain                = var.auth_domain_prefix
  user_pool_id          = aws_cognito_user_pool.family.id
  managed_login_version = 2
}

# A public client (no secret): the PWA uses the authorization code flow with PKCE.
resource "aws_cognito_user_pool_client" "pwa" {
  name         = "garaged-pwa"
  user_pool_id = aws_cognito_user_pool.family.id

  generate_secret                      = false
  allowed_oauth_flows_user_pool_client = true
  allowed_oauth_flows                  = ["code"]
  allowed_oauth_scopes                 = ["openid", "email", "profile", "aws.cognito.signin.user.admin"] # the last: so the API can count your passkeys
  supported_identity_providers         = ["COGNITO"]
  callback_urls                        = [for o in local.app_origins : "${o}/"]
  logout_urls                          = [for o in local.app_origins : "${o}/"]
  explicit_auth_flows                  = ["ALLOW_USER_AUTH", "ALLOW_USER_SRP_AUTH", "ALLOW_REFRESH_TOKEN_AUTH"]
  prevent_user_existence_errors        = "ENABLED"
  enable_token_revocation              = true

  # Short access tokens; a month between sign-ins on a phone.
  access_token_validity  = 60
  id_token_validity      = 60
  refresh_token_validity = 30
  token_validity_units {
    access_token  = "minutes"
    id_token      = "minutes"
    refresh_token = "days"
  }
}

# Managed login (v2) shows nothing without a style for the client.
resource "aws_cognito_managed_login_branding" "pwa" {
  user_pool_id                = aws_cognito_user_pool.family.id
  client_id                   = aws_cognito_user_pool_client.pwa.id
  use_cognito_provided_values = true
}
