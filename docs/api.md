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

`intent` is `open`, `close`, `stop` or `press`. A `202` means the command reached IoT Core, not that the door moved.

**Press while part-way (v2).** A `press` while the door is `PARTIAL` or `FAULT` is first checked by the Pi's camera ([v2.md](v2.md) section 1). If the door looks like it's moving, the ack's `code` is `moving` and nothing is pressed; the app asks "Press anyway?" and sends `{"intent": "press", "confirm_motion": true}`, which skips the check. `confirm_motion` is only passed on for people in the app (the Lambda drops it for voice keys, and the Pi ignores it from anything but an app source). By voice, `moving` is spoken as "The door looks like it's moving, so I didn't press the button.", and a camera that can't see the door gives `no_camera`: "I can't see the door right now, so I didn't press the button. Use the app or the wall button." The ack also carries `motion_check` and `motion_check_ms`.

**Voice keys get the result too.** For a voice key, the Lambda publishes first and then looks for the Pi's ack every 150 ms for up to 5 s, and adds it to the `202` as `ack` (or `null`) with a spoken `speech`, e.g. `"speech": "The garage is already closed."` The door is never held up by this; the shortcut just answers truthfully. The app doesn't wait: it polls `GET /commands/{id}`. Setup for Siri and Galaxy: [voice.md](voice.md).

**Every response has `speech`.** Errors carry one too (`"This phone can only close the garage."`, `"The garage was just used. Try again in a few seconds."`, ...), so a shortcut can always say the one field. The sentences are in [speech.go](../api/internal/api/speech.go). The Pi still applies the door rules: `open` on an open door does nothing, and it never presses while the door is moving unless the intent is `stop`. The result shows up at `GET /commands/{id}` about 0.1 s later (0.5 s if it pressed).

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
     "reported_at": 1796944102.459, "report_age_s": 23, "online": true,
     "speech": "The garage is open, and has been for 18 hours and 38 minutes."}
```

`speech` says it in a sentence: "The garage is open, and has been for 25 minutes." `online` is false when the last report is more than 11 minutes old (the Pi reports at least every 5 minutes). `fault` is present only in `FAULT`. `close_paused` is true after the door reversed by itself while closing: close by voice (voice keys, Google Home) is refused (ack code `paused`) until someone closes it from the app, where they can check the camera first, or uses the wall button, and `speech` says so ([state-machine.md](state-machine.md)). `health` is the Pi's last readings (CPU temperature, Wi-Fi signal and drops, uptime; [observability.md](observability.md)). `503 no_state` means the Pi has never reported.

Since session 14, for signed-in people: `online` is also false as soon as IoT Core says the Pi disconnected after its last report (`link: "disconnected"`, within ~45 s), so the app can switch to home Wi-Fi without waiting 11 minutes; and `lan` says where to find the Pi on home Wi-Fi (`ip`, `port`, `fingerprint`, `host`; admins also get the allow-list's state and the queue). A request header `X-Lan-Probe: ok=1;ms=140` reports the app's last readiness probe ([lan.md](lan.md)).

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

The activity log, newest first: up to 50 door state changes and 50 camera views. For anyone signed in to the app; a voice key gets `403`.

```json
200 {"events": [
  {"at": 1796944140.2, "kind": "state", "state": "CLOSED", "source": "app (Mom)", "reason": "arrived"},
  {"at": 1796944102.0, "kind": "view", "state": "", "source": "app (Dad)"},
  {"at": 1796944090.5, "kind": "live", "state": "", "source": "app (Mom)"}]}
```

State changes come from the Pi, so a door moved by the wall button or a remote is there too (`source: "local"`). The IoT rule `garaged_state_to_events` copies each accepted shadow update into `garaged-events`, keyed by `state_since`: the 5-minute heartbeats rewrite the same item, and only a real change adds one. Kept 90 days. Views are the snapshot requests (`view`) and live viewings (`live`) in the audit log. `lan` events (session 14) are taps over home Wi-Fi during an outage, uploaded by the Pi once it's back: `{"kind": "lan", "state": "open", "source": "Mom", "reason": "pressed", "approx": false}` (`state` is the intent, `reason` the Pi's answer, `approx` if the Pi's clock may have been wrong). The app shows resting states only (the moves in between are implied) and merges repeated camera checks.

Cats seen by the night watch (session 16) are `{"at": 1798095600.123, "kind": "cat", "photo": "d-1798095600123"}`; `photo` is left out once the photo is deleted (7 days) or if it couldn't be saved.

## `GET /doors/1/detections/{id}/photo`

A cat's photo, for anyone signed in to the app (a voice key gets `403`): `200 {"id": "d-1798095600123", "url": "https://...", "expires_in": 60}`. `404 no_photo` for any other kind of id, or after 7 days. How cats are found: [vision.md](vision.md).

## `GET /doors/1/settings` · `PUT /doors/1/settings`

The open-too-long alert's settings. Anyone signed in to the app can read them; only `garage-admins` can change them. A voice key gets `403` on both.

```json
200 {"door": "1", "open_alert_min": 90, "open_reminder_min": 60,
     "updated_at": "2026-12-16T22:46:04Z", "updated_by": "Safwan",
     "limits": {"open_alert_min": {"min": 15, "max": 720}, "open_reminder_min": {"min": 15, "max": 240, "off": 0}}}
```

```bash
curl -X PUT "$APP/doors/1/settings" -H "Authorization: Bearer $ACCESS_TOKEN" -d '{"open_alert_min": 60}'
```

Send any of the fields. Whole minutes: `open_alert_min` 15-720 (default 90), `open_reminder_min` 0 (off) or 15-240 (default 60). Anything else (out of range, `90.5`, `"90"`, an unknown field) is `400`; a family member gets `403`. Every real change goes to the audit log as `kind: "admin"`, `action: "settings.update"`, with `detail` like `open_alert_min 90 -> 60`. A change never touches the door, works in any door state, and applies on the next check, even to a door that's already open.

The 15-minute floor is the Terraform variable `open_alert_floor_min`. To test the alert without waiting, lower it for a while: `terraform apply -var open_alert_floor_min=2`, set the alert to 2 minutes, open the door, then put the alert back to 90 and apply again without the variable. The check never uses a value below the current floor, so a forgotten test value stops mattering once the floor is back.

## `GET /doors/1/health/travel` · `POST /doors/1/health/travel/baseline`

How long the door takes, for the Device health card ([maintenance.md](maintenance.md)). Admins only; everyone else, voice keys included, gets `403`.

```json
200 {"door": "1", "checked_at": 1797993559, "outdoor_c": 1.2, "cycles": 28, "counting_since": 1797313545, "timeouts_7d": 3,
     "up": {"status": "ok", "runs": 60, "needed": 40, "slow_7d": 0, "drift_s": 0.02, "recent_s": 12.87, "watch_s": 0.3, "alert_s": 0.5,
            "baseline": {"median_s": 12.85, "slope_s_per_c": -0.004, "sigma_s": 0.036, "t_ref_c": 0.1, "t_min_c": -7.3, "t_max_c": 2, "runs": 40, "fitted_at": 1799000000},
            "points": [{"at": 1797313563, "travel_s": 12.826, "normal_s": 12.832, "outdoor_c": 1.6}]},
     "down": {"status": "collecting", "runs": 17, "needed": 40, "slow_7d": 0, "points": []}}
```

`status` is `collecting`, `ok`, `watch`, `alert` or `no_baseline`, as of the last daily check. `points` are the last 90 days' full runs; `normal_s` is the run brought to the baseline's temperature.

`POST .../baseline` takes `{"mode": "all"}` (refit over every run so far; `409` with fewer than 40 each way) or `{"mode": "fresh"}` (start collecting again from now), and answers with the same body. Audited as `travel.baseline.all` / `travel.baseline.fresh`.

## Push notifications

Signed-in people only (`403` for a voice key):

| Route | Does |
| --- | --- |
| `GET /push/key` | `{"public_key": "B..."}`: the VAPID key the app subscribes with |
| `POST /push/subscriptions` | body: the browser's `PushSubscription.toJSON()`. `201 {"id", "device"}`. Saving the same phone again refreshes it; at most 10 per person (`409`) |
| `DELETE /push/subscriptions/{id}` | stop pushing to one of your phones. `id` is the first 32 hex characters of the endpoint's SHA-256 |
| `POST /push/test` | "Notifications are on" to all your phones: `200 {"sent", "removed", "failed"}`, `409` if you have none |

Subscriptions live in `garaged-push`, keyed by person and id, so nobody can list or remove anyone else's. The endpoint must be `https` on a known push service (Apple, Google FCM, Mozilla, Windows), which stops the Lambda being used to send requests anywhere else. The app re-sends its subscription on every start, in case the browser replaced it.

Messages are encrypted for each browser (RFC 8291, `aes128gcm`) and signed with the VAPID key (RFC 8292), using only Go's standard library ([webpush.go](../api/internal/api/webpush.go), checked against the RFC's test vector). The private key is a SecureString in SSM (`/garaged/vapid-private-key`), written by `go run ./cmd/vapid` and read by the Lambdas at the first push, so it's never in the repo or the Terraform state. A new key means every phone has to turn alerts off and on again; `go run ./cmd/vapid -rotate` does it after a leak.

A push service answering `404` or `410` means the phone unsubscribed: that subscription is deleted. One saved in the last minute is kept anyway, because FCM was seen answering `410` for a subscription made under a second earlier.

## Open-too-long alert

The Lambda `garaged-alerts` runs every 5 minutes (EventBridge Scheduler). It reads the shadow, and when the door has been `OPEN` or `PARTIAL` for `open_alert_min` it pushes to every phone of everyone whose access is active (restricted or removed people get nothing):

> **Garage has been open for 1 h 30 min**
> Opened by the wall button or a remote. Tap to check the camera or close it.

Then a reminder every `open_reminder_min` ("Garage is still open: 2 h 30 min") until the state changes. A new state (closing, or going back up after a reversal) starts the clock again. A report older than 11 minutes (the Pi is offline) sends nothing; the offline alarm (session 11) covers that. Messages have `Urgency: high`, a 15-minute TTL, and one tag, so a reminder replaces the last alert on screen instead of piling up.

Each send is claimed first with a conditional write to `garaged-settings` (`door-1#alert`: which opening, when, how many). A retried or overlapping run fails the claim and sends nothing, so nobody gets the same alert twice. Failed runs aren't retried; the next run is 5 minutes later. Each run logs one line to `/aws/lambda/garaged-alerts`, e.g. `{"action": "none", "why": "door is CLOSED"}`.

## `GET /me`

```json
200 {"kind": "person", "name": "Safwan", "admin": true, "door": "1", "passkeys": 2,
     "google_home": true, "google_pin": false}
```

`google_home`: Google Home is set up for this garage. `google_pin` (people only): whether you've set a Google Home PIN. `home_access`: home access is set up; `lan_keys` (people only): your LAN passkeys (`id`, `label`, `added_at`).

## `POST /me/lan-keys` · `DELETE /me/lan-keys/{id}`

Turns home access on or off for one phone ([lan.md](lan.md)). People only (a voice key gets 403). The body is the new LAN passkey's public half: `{"id": "<credential id, base64url, 16-255 bytes>", "spki": "<public key, base64url DER: P-256, RSA 2048+ or Ed25519>", "label": "iPhone app"}` (label up to 40 characters). `201 {"id", "label", "added_at", "published"}`; `409 too_many` past 5 phones. Audited as `lan_key.add` / `lan_key.remove`; adding one pushes the other admins ("Mom turned on home access (iPhone app)"). Either way the allow-list is published to the Pi at once (`published: false` if that failed: the daily publish catches up). `404` while home access isn't set up.

## `PUT /me/cat-alerts`

Your own cat alerts ([vision.md](vision.md)), for anyone signed in to the app; a voice key gets `403`. `GET /me` has them as `cats`.

```json
200 {"on": true, "hours": "23:00-05:30", "cooldown_min": 30,
     "limits": {"cooldown_min": {"min": 10, "max": 240}}, "sent_to_garage": true}
```

Send any of `on` (default `false`), `hours` (default `"02:00-04:00"`: garage time, two different times, past midnight allowed) and `cooldown_min` (10-240, default 30). Changing the first two tells the Pi to watch during everyone's hours; `sent_to_garage: false` means it hears of it at the daily publish, or when you save again. Changes go to the audit log as `cat_alerts.update`. Nobody, admins included, can change someone else's.

## `PUT /me/google-pin` · `DELETE /me/google-pin`

Sets (`{"pin": "4826"}`) or removes your own PIN for opening with Google Home. With one, Google asks for it before opening; without one, it doesn't. People only (a voice key gets 403). 4 to 8 digits, not all one digit and not a straight run like 1234 (400 `bad_pin`). Stored as a salted PBKDF2-SHA256 hash; setting it clears any wrong-PIN lockout. Audited as `google_pin.set` / `google_pin.remove` (never the PIN). `200 {"google_pin": true}`.

## `POST /google/fulfillment`

Google Home's smart-home fulfillment (SYNC, QUERY, EXECUTE, DISCONNECT). Accepts only access tokens from the Cognito client `garaged-google-home`; every other route refuses them. 404 while Google Home isn't set up. Setup and behaviour: [google-home.md](google-home.md).

## Admin routes

Signed-in `garage-admins` only. Everyone else, and every voice key, gets `403 forbidden`. Every change is written to the audit log as `kind: "admin"` (who, action, target).

| Route | Body | Does |
| --- | --- | --- |
| `GET /admin/keys` | | every voice key: id, name, scope, status, created, last used (never the secret or its hash) |
| `POST /admin/keys` | `{"name": "Dad's iPhone", "scope": "close-only"}` | `201` with `secret`, the only time it's shown |
| `POST /admin/keys/{id}/restrict` · `allow` · `revoke` | | `200 {"status": ...}`; a revoked key can't come back (`404`) |
| `GET /admin/people` | | everyone: id (Cognito sub), name, email, role, status, `you`, `lan_keys` |
| `POST /admin/people` | `{"name": "Mom", "email": "...", "admin": false}` | Cognito invite (emails a temporary password); `409` if someone with access has that email. A removed person (or an invite that failed half-way) gets a new account; the old one, with its passkeys, is deleted |
| `POST /admin/people/{id}/restrict` · `allow` · `remove` | | you can't act on yourself (`400`); also publishes the home-access allow-list |
| `DELETE /admin/people/{id}/lan-keys/{key}` | | removes one of their LAN passkeys and publishes the allow-list |

Names are 1-40 letters, digits, spaces and `_ . ' -`; curly apostrophes from phone keyboards are straightened.

## Audit log

Table `garaged-audit`, key `id` + `kind`:

- `kind = "cmd"`, written by the Lambda for every command, including refused ones: `intent`, `outcome` (`sent`, `publish_failed`, `rate_limited`, `forbidden`), `token_id`, `actor` (device name), `owner`, `source`, `ip`, `api_at`, `issued_at`, `published_at` (ms), and `detail` for refusals.
- `kind = "ack"`, written by the IoT rule `garaged_acks_to_audit` from `garage/door-1/acks`: the Pi's ack fields plus `logged_at`.
- Taps over home Wi-Fi (session 14, ids `h-...`): both items written by the rules `garaged_lan_audit_cmd` / `garaged_lan_audit_ack` from `garage/door-1/audit`, with `via: "lan"`, `token_id` the person's sub and `approx` ([iot.md](iot.md#home-access-session-14)).

The GSI `by_door` (`door`, `api_at`) lists one door's commands by time. Only `cmd` items have `door`, so acks stay out of it. Requests that fail auth aren't in the table (there's no one to attribute them to); they are in the Lambda and API Gateway logs.

## Logs

- `/aws/lambda/garaged-api`: one JSON line per request with route, status, `token_id`, `command_id`, `store_ms`, `publish_ms` and total `ms`. Tokens are never logged.
- `/aws/apigateway/garaged-api`: API Gateway access log (IP, route, status, latency).
- `/garaged/iot-rule-errors`: the ack rule's failures.
- `/aws/lambda/garaged-alerts`: one line per open-too-long check, and each push that failed.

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
scripts/api-build.sh                       # linux/arm64 "bootstrap" for both Lambdas
cd infra/main && terraform apply           # zips it and updates the function
```
