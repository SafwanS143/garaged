# infra

Terraform for AWS, region `ca-central-1`. Two stacks:

| Stack        | What                                                                 | State                                    |
| ------------ | -------------------------------------------------------------------- | ---------------------------------------- |
| `bootstrap/` | The S3 bucket for Terraform state (versioned, encrypted, TLS only)   | local, gitignored (applied once)         |
| `main/`      | Everything else: so far the IoT thing, certificate and device policy | `s3://garaged-tfstate-<account>/main/`   |

`main` locks its state with S3's native lock file (`use_lockfile = true`), so there's no DynamoDB lock table.

## First time

```bash
aws sso login --profile garaged
scripts/tf-init.sh          # creates the state bucket if needed, then inits main
scripts/deploy.sh           # the Pi needs device/pi/iot-keygen.sh
scripts/iot-provision.sh    # key + CSR on the Pi -> terraform apply -> cert + endpoint on the Pi
```

## Day to day

```bash
export AWS_PROFILE=garaged
cd infra/main
terraform plan
terraform apply
```

## The device certificate

The Pi generates its own P-256 private key (`/etc/garaged/certs/device.key`, owner `garaged`, mode 0400) and only the CSR leaves it. Terraform registers the CSR (`aws_iot_certificate` with `csr`), so the private key is never in Terraform state, in the repo, or on the laptop. The CSR is in `main/device/` (gitignored).

To rotate the key: on the Pi, delete `device.key` and `device.csr` from `/etc/garaged/certs`, then run `scripts/iot-provision.sh` again. Terraform replaces the certificate.

## Device policy

The certificate can connect only as client ID `garage-door-1` (and only while attached to that thing), receive only `garage/door-1/commands`, publish only `garage/door-1/acks`, and get/update its own shadow. It can't publish commands, and it can't subscribe to `shadow/update/delta`. See [iot.tf](main/iot.tf) and [docs/iot.md](../docs/iot.md).
