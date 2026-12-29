# infra

Terraform for AWS, region `ca-central-1`. Two stacks:

| Stack        | What                                                                 | State                                    |
| ------------ | -------------------------------------------------------------------- | ---------------------------------------- |
| `bootstrap/` | The S3 bucket for Terraform state (versioned, encrypted, TLS only)   | local, gitignored (applied once)         |
| `main/`      | Everything else (below) | `s3://garaged-tfstate-<account>/main/`   |

`main` locks its state with S3's native lock file (`use_lockfile = true`), so there's no DynamoDB lock table.

## First time

Set up the Pi with [scripts/pi-setup.sh](../scripts/pi-setup.sh), then from the laptop, in the repo root:

```bash
aws sso login --profile garaged
export AWS_PROFILE=garaged
scripts/tf-init.sh          # creates the state bucket if needed, then inits main
(cd api && go run ./cmd/vapid)   # the Web Push key pair, once
scripts/api-build.sh        # the Lambdas: Terraform zips them
scripts/deploy.sh           # garaged on the Pi, on simulated hardware until its config says otherwise
scripts/iot-provision.sh    # key + CSR on the Pi -> terraform apply -> cert + endpoint on the Pi
scripts/web-deploy.sh       # the app
python scripts/people.py add "You" you@example.com --admin
```

`alarm_email` goes in an untracked `main/terraform.tfvars`. The Pi's settings are in `/etc/garaged/garaged.toml` ([all of them, with notes](../device/pi/garaged.toml)): set `hardware = "real"` once the relay and reeds are wired.

## Day to day

```bash
export AWS_PROFILE=garaged
scripts/api-build.sh        # Terraform zips what this builds
cd infra/main
terraform plan
terraform apply
```

## The device certificate

The Pi generates its own P-256 private key (`/etc/garaged/certs/device.key`, owner `garaged`, mode 0400) and only the CSR leaves it. Terraform registers the CSR (`aws_iot_certificate` with `csr`), so the private key is never in Terraform state, in the repo, or on the laptop. The CSR is in `main/device/` (gitignored).

To rotate the key: on the Pi, delete `device.key` and `device.csr` from `/etc/garaged/certs`, then run `scripts/iot-provision.sh` again. Terraform replaces the certificate.

## Device policy

The certificate can connect only as client ID `garage-door-1` (and only while attached to that thing), receive only its own door's requests and config, publish only its own reports (acks, timings, moves, ...), and get/update its own shadow. It can't publish commands, and it can't subscribe to `shadow/update/delta`. See [iot.tf](main/iot.tf) and [docs/iot.md](../docs/iot.md).

## What's where

| File | What |
| --- | --- |
| [iot.tf](main/iot.tf) | The thing, its certificate and policy |
| [api.tf](main/api.tf) | API Gateway, the API Lambda, its tables, and the rules that log acks and door events |
| [cognito.tf](main/cognito.tf), [google.tf](main/google.tf) | Sign-in for the family, and Google Home's account link |
| [web.tf](main/web.tf), [waf.tf](main/waf.tf) | The app: a private bucket behind CloudFront and AWS WAF |
| [snapshots.tf](main/snapshots.tf), [live.tf](main/live.tf) | Photos (deleted after 7 days) and live video |
| [alerts.tf](main/alerts.tf), [vision.tf](main/vision.tf) | The alerts Lambda and its schedule; cat sightings |
| [lan.tf](main/lan.tf), [history.tf](main/history.tf) | Home access over Wi-Fi; internet outages and door moves |
| [observability.tf](main/observability.tf), [security.tf](main/security.tf) | Metrics, alarms, dashboard; CloudTrail and Access Analyzer |

Each Lambda's role can use only its own tables and topics, and tests check the code's calls against these policies ([docs/testing.md](../docs/testing.md)).
