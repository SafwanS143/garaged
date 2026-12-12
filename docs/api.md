# The HTTP API

Phones and voice assistants talk to an API Gateway HTTP API in `ca-central-1`. One Go Lambda handles every route. It checks the caller, rate-limits, writes the audit log, and publishes the command to the Pi through AWS IoT Core. Code: [api/](../api/); infrastructure: [infra/main/api.tf](../infra/main/api.tf) and [snapshots.tf](../infra/main/snapshots.tf).

```
phone ──HTTPS──> API Gateway ──> Lambda ──┬──> DynamoDB  token check, rate limit + audit (one transaction)
                                          └──> IoT Core ──MQTT──> Pi
Pi ──ack──> IoT Core ──IoT rule──> DynamoDB  (the ack, stored next to its command)
```

The base URL is the `api_url` Terraform output: `https://<api-id>.execute-api.ca-central-1.amazonaws.com/doors/1`.

## Auth

Every route needs a device token:

```
Authorization: Bearer gdt_...
```

Tokens are 256 random bits (`gdt_` + 43 base64url characters). Only their SHA-256 hash is stored, in the `garaged-tokens` table. `scripts/tokens.py` mints, lists and revokes them. A revoked token is refused on its next request, because the lookup is a strongly consistent read. Unknown and revoked tokens get the same `401`.

Each token has a scope:

| Scope        | Can                                     |
| ------------ | --------------------------------------- |
| `operate`    | open, close, stop, press; read status and snapshots |
| `close-only` | close, stop; read status and snapshots              |

Cognito logins for the PWA join in session 8, on the same routes.

## `POST /doors/1/commands`

```bash
curl -X POST "$URL/commands" -H "Authorization: Bearer $TOKEN" -d '{"intent":"close"}'
```

```json
202 {"id": "c-1796944125809-e8176b4c", "intent": "close", "status": "sent", "issued_at": 1796944125.809,
     "message": "sent to the door; GET /doors/1/commands/c-... for the result"}
```

`intent` is `open`, `close`, `stop` or `press`. A `202` means the command reached IoT Core, not that the door moved. The Pi still applies the door rules: `open` on an open door does nothing, and it never presses while the door is moving unless the intent is `stop`. The result shows up at `GET /commands/{id}` about 0.1 s later (0.5 s if it pressed).

The Pi receives:

```json
{"id": "c-...", "intent": "close", "issued_at": 1796944125.809, "ttl": 10, "warn_s": 0, "source": "voice (Safwan's iPhone)"}
```

([docs/iot.md](iot.md) has the full contract.) `warn_s` is always 0 until the pre-close beep setting arrives in session 9.

**Rate limit:** one command per 3 s per door, and 20 per clock hour. Over the limit gets `429` with `Retry-After` (seconds). `stop` is exempt from both: it can only stop a moving door, so it must always get through, even right after an open or close.

The limit and the audit entry are one DynamoDB transaction (`TransactWriteItems`): a cooldown item updated only if the last command is 3 s old, an hourly counter incremented only if it is under 20 (both expire by TTL), and the audit item. Either all three are written or none is, and two taps at the same instant can't both get through. The command is published only after the transaction succeeds, so nothing reaches the door without an audit entry.

| Status | `error`          | When                                                   |
| ------ | ---------------- | ------------------------------------------------------ |
| 400    | `bad_request`    | body isn't `{"intent": ...}` with a known intent       |
| 401    | `unauthorized`   | no token, malformed, unknown or revoked                |
| 403    | `forbidden`      | the token's scope doesn't allow this intent            |
| 404    | `no_door`        | any door but `1`                                       |
| 429    | `rate_limited`   | see above                                              |
| 502    | `store_error`, `publish_failed` | DynamoDB or IoT Core failed; nothing was sent |

## `GET /doors/1/status`

Reads the thing's shadow (what the Pi last reported):

```json
200 {"door": "1", "state": "OPEN", "state_since": 1796877038.817, "for_s": 67087, "source": "app",
     "reason": "arrived", "reeds": {"closed": false, "open": true},
     "reported_at": 1796944102.459, "report_age_s": 23, "online": true}
```

`online` is false when the last report is more than 11 minutes old (the Pi reports at least every 5 minutes). `fault` is present only in `FAULT`. `503 no_state` means the Pi has never reported.

## `GET /doors/1/commands/{id}`

A command from the audit log, and the Pi's ack once it arrives:

```json
200 {"id": "c-...", "intent": "close", "status": "sent", "by": "Safwan's iPhone",
     "api_at": 1796944125.771, "published_at": 1796944125.844,
     "ack": {"ok": true, "code": "pressed", "message": "closing", "state": "CLOSING",
             "received_at": 1796944125.888, "done_at": 1796944126.289},
     "timings": {"api_to_publish_ms": 73, "api_to_pi_ms": 117, "pi_handling_ms": 401}}
```

`ack` is `null` until the Pi replies. If it never does, the Pi didn't get the command within its 10 s ttl (offline, or the clock is off). `ack.code` is the Pi's verdict: `pressed`, `noop`, `refused`, `scheduled`, `cancelled`, `expired`, ... (see [docs/iot.md](iot.md#ack)).

`timings` are the hops in ms. `api_to_pi_ms` runs from API Gateway receiving the request to the Pi receiving the command. It compares AWS's clock with the Pi's (NTP), so it can be off by a few ms. `pi_handling_ms` includes the 400 ms relay pulse when the Pi pressed.

## `POST /doors/1/snapshots`

Asks the Pi for a photo. No body.

```json
202 {"id": "s-1796944125809-e8176b4c", "status": "pending",
     "message": "the Pi is taking a photo; GET /doors/1/snapshots/s-... in a few seconds"}
```

The Lambda presigns a 60 s S3 PUT for `door-1/<id>.jpg` in the private bucket `garaged-snapshots-<account>` and sends it to the Pi on `garage/door-1/snapshots` ([iot.md](iot.md#snapshot-request)). The Pi takes the photo and uploads it straight to S3, so the photo never passes through the Lambda and the Pi has no AWS credentials.

Snapshots are audited like commands (`intent: "snapshot"`), so the log shows who looked at the garage. They don't count toward the door's rate limit, so a photo never blocks an open or close. The Pi takes one at a time and answers `busy` to the rest. Photos are deleted after 7 days (S3 lifecycle rule).

## `GET /doors/1/snapshots/{id}`

```json
200 {"id": "s-...", "status": "ready", "url": "https://garaged-snapshots-....s3.ca-central-1.amazonaws.com/door-1/s-....jpg?X-Amz-...",
     "expires_in": 60, "taken_at": 1796944127.9, "bytes": 231044, "requested_at": 1796944125.771,
     "timings": {"api_to_pi_ms": 118, "capture_ms": 1650, "upload_ms": 310}}
```

`status` is `pending` until the Pi acks (poll every second or so; it takes about 2-3 s). Then it's `ready` with a presigned GET valid for 60 s (ask again for a fresh one), or `failed` with the Pi's `code` and `message` (`camera_error`, `upload_failed`, `busy`, `expired`). With no ack after 30 s it's `failed` / `no_reply`: the Pi is probably offline.

## Audit log

Table `garaged-audit`, key `id` + `kind`:

- `kind = "cmd"`, written by the Lambda for every command, including refused ones: `intent`, `outcome` (`sent`, `publish_failed`, `rate_limited`, `forbidden`), `token_id`, `actor` (device name), `owner`, `source`, `ip`, `api_at`, `issued_at`, `published_at` (ms), and `detail` for refusals.
- `kind = "ack"`, written by the IoT rule `garaged_acks_to_audit` from `garage/door-1/acks`: the Pi's ack fields plus `logged_at`.

The GSI `by_door` (`door`, `api_at`) lists one door's commands by time. Only `cmd` items have `door`, so acks stay out of it. Requests that fail auth aren't in the table (there's no one to attribute them to); they are in the Lambda and API Gateway logs.

## Logs

- `/aws/lambda/garaged-api`: one JSON line per request with route, status, `token_id`, `command_id`, `store_ms`, `publish_ms` and total `ms`. Tokens are never logged.
- `/aws/apigateway/garaged-api`: API Gateway access log (IP, route, status, latency).
- `/garaged/iot-rule-errors`: the ack rule's failures.

All keep 14 days. API Gateway also caps the whole API at 5 requests/s (burst 10), well above what a family uses, so a leaked URL can't run up a bill.

## Measured (Dec 10, 2026, Pi on fake hardware)

Twelve `stop` commands, 1 s apart, from the laptop on home Wi-Fi:

| Hop                                   | Median | Max    |
| ------------------------------------- | ------ | ------ |
| API Gateway in -> IoT publish done    | 38 ms  | 72 ms  |
| API Gateway in -> Pi receives command | 82 ms  | 119 ms |
| curl round trip (laptop)              | 170 ms | 223 ms |

Lambda cold start: 69 ms init. The first request in a new container also pays for the TLS handshakes to DynamoDB and IoT Core (~0.5 s in total).

## Try it

```bash
python scripts/tokens.py mint "Safwan's iPhone" --owner Safwan   # prints the token once
URL=$(terraform -chdir=infra/main output -raw api_url)
TOKEN=gdt_...

curl -s -H "Authorization: Bearer $TOKEN" "$URL/status"
curl -s -H "Authorization: Bearer $TOKEN" -X POST "$URL/commands" -d '{"intent":"open"}'
curl -s -H "Authorization: Bearer $TOKEN" "$URL/commands/<id from above>"

curl -s -H "Authorization: Bearer $TOKEN" -X POST "$URL/snapshots"
curl -s -H "Authorization: Bearer $TOKEN" "$URL/snapshots/<id from above>"   # open the url within 60 s

python scripts/tokens.py list
python scripts/tokens.py revoke t-...
```

## Deploying a change

```bash
scripts/api-build.sh                       # linux/arm64 "bootstrap"
cd infra/main && terraform apply           # zips it and updates the function
```
