# The HTTP API

Phones and voice assistants talk to an API Gateway HTTP API in `ca-central-1`. One Go Lambda handles every route. It checks the caller, rate-limits, writes the audit log, and publishes the command to the Pi through AWS IoT Core. Code: [api/](../api/); infrastructure: [infra/main/api.tf](../infra/main/api.tf) and [snapshots.tf](../infra/main/snapshots.tf).

```
phone ──HTTPS──> API Gateway ──> Lambda ──┬──> DynamoDB  token check, rate limit + audit (one transaction)
                                          └──> IoT Core ──MQTT──> Pi
Pi ──ack──> IoT Core ──IoT rule──> DynamoDB  (the ack, stored next to its command)
```

The base URL is the `api_url` Terraform output: `https://<api-id>.execute-api.ca-central-1.amazonaws.com/doors/1`.

## Auth

Every route takes one of two bearer tokens:

```
Authorization: Bearer gdt_...      a voice key (Siri / Galaxy shortcut)
Authorization: Bearer eyJ...       a Cognito access token (the PWA)
```

**Voice keys** are 256 random bits (`gdt_` + 43 base64url characters). Only their SHA-256 hash is stored, in the `garaged-tokens` table. Admins make them in the PWA (Settings > Voice and shortcuts) or with `scripts/tokens.py`; the secret is shown once. Each has a scope:

| Scope        | Can                                     |
| ------------ | --------------------------------------- |
| `operate`    | open, close, stop, press; read status and snapshots |
| `close-only` | close, stop; read status and snapshots              |

**People** sign in to the PWA through Cognito managed login (passkeys; a temporary password the first time). The Lambda checks the access token's signature against the user pool's public keys, its expiry, issuer, `token_use` and app client, then reads `cognito:groups`: `garage-admins` may use the admin routes. People may do everything `operate` allows. Their commands are sourced `app (<name>)`.

**Restrict, revoke, remove.** Both kinds are looked up in DynamoDB on every request with a strongly consistent read, so a change applies to the very next tap (a Cognito token alone would stay valid for up to an hour):

| Status | Voice key | Person | Response |
| --- | --- | --- | --- |
| restricted | refused until an admin allows it again | same | `403 restricted` |
| revoked / removed | permanent (removing also disables the Cognito user and signs them out everywhere) | | `401 unauthorized` |
| unknown | | signed in but not in `garaged-people` | `401` / `403 not_set_up` |

Unknown and revoked voice keys get the same `401`, so the API doesn't say which.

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
{"id": "c-...", "intent": "close", "issued_at": 1796944125.809, "ttl": 10, "source": "voice (Safwan's iPhone)"}
```

([docs/iot.md](iot.md) has the full contract.)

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

`ack` is `null` until the Pi replies. If it never does, the Pi didn't get the command within its 10 s ttl (offline, or the clock is off). `ack.code` is the Pi's verdict: `pressed`, `noop`, `refused`, `invalid`, `expired`, ... (see [docs/iot.md](iot.md#ack)).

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

## `POST /doors/1/live`

Starts live video, or keeps it going. Signed-in people only: a voice key gets 403.

`{}` (or no body) is a tap. The Lambda audits it (`intent: "live"`), tells the Pi to start (`garage/door-1/live`, [iot.md](iot.md#live-video-request)) and returns how to join the door's Kinesis Video Streams signalling channel:

```json
200 {"id": "l-1797447867982-783052a0", "client_id": "l-1797447867982-783052a0",
     "channel_arn": "arn:aws:kinesisvideo:ca-central-1:<account>:channel/garage-door-1/...",
     "signaling_url": "wss://v-....kinesisvideo.ca-central-1.amazonaws.com/?X-Amz-ChannelARN=...&X-Amz-Signature=...",
     "ice_servers": [{"urls": ["stun:stun.kinesisvideo.ca-central-1.amazonaws.com:443"]},
                     {"urls": ["turn:...:443?transport=udp", "turns:...:443?transport=tcp"], "username": "...", "credential": "..."}],
     "renew_every_s": 25, "idle_s": 60, "max_s": 600}
```

`signaling_url` is signed with the Lambda's role for this one viewer and is valid for 60 s; the TURN credentials last about 5 minutes. `{"renew": true}` every `renew_every_s` while live video is on screen keeps the Pi streaming (`200 {"status": "renewed"}`): no audit entry, no new URL. The Pi stops `idle_s` after the last start or renew, and `max_s` after the last start whatever happens. The whole flow is in [live.md](live.md).

## `GET /doors/1/events`

The activity log, newest first: up to 50 door state changes and 50 camera views.

```json
200 {"events": [
  {"at": 1796944140.2, "kind": "state", "state": "CLOSED", "source": "app (Mom)", "reason": "arrived"},
  {"at": 1796944102.0, "kind": "view", "state": "", "source": "app (Dad)"},
  {"at": 1796944090.5, "kind": "live", "state": "", "source": "app (Mom)"}]}
```

State changes come from the Pi, so a door moved by the wall button or a remote is there too (`source: "local"`). The IoT rule `garaged_state_to_events` copies each accepted shadow update into `garaged-events`, keyed by `state_since`: the 5-minute heartbeats rewrite the same item, and only a real change adds one. Kept 90 days. Views are the snapshot requests (`view`) and live viewings (`live`) in the audit log. The app shows resting states only (the moves in between are implied) and merges repeated camera checks.

## `GET /me`

```json
200 {"kind": "person", "name": "Safwan", "admin": true, "door": "1"}
```

## Admin routes

Signed-in `garage-admins` only. Everyone else, and every voice key, gets `403 forbidden`. Every change is written to the audit log as `kind: "admin"` (who, action, target).

| Route | Body | Does |
| --- | --- | --- |
| `GET /admin/keys` | | every voice key: id, name, scope, status, created, last used (never the secret or its hash) |
| `POST /admin/keys` | `{"name": "Dad's iPhone", "scope": "close-only"}` | `201` with `secret`, the only time it's shown |
| `POST /admin/keys/{id}/restrict` · `allow` · `revoke` | | `200 {"status": ...}`; a revoked key can't come back (`404`) |
| `GET /admin/people` | | everyone: id (Cognito sub), name, email, role, status, `you` |
| `POST /admin/people` | `{"name": "Mom", "email": "...", "admin": false}` | Cognito invite (emails a temporary password); `409` if the email has an account |
| `POST /admin/people/{id}/restrict` · `allow` · `remove` | | you can't act on yourself (`400`) |

Names are 1-40 letters, digits, spaces and `_ . ' -`; curly apostrophes from phone keyboards are straightened.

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
