# The IoT Core link

The Pi keeps one outbound MQTT connection to AWS IoT Core (TLS on port 8883, X.509 client certificate, client ID `garage-door-1`). Nothing connects in to the Pi. Code: [device/garaged/cloud.py](../device/garaged/cloud.py); policy: [infra/main/iot.tf](../infra/main/iot.tf).

## Topics

| Topic                                              | Direction  | What                                       |
| -------------------------------------------------- | ---------- | ------------------------------------------ |
| `garage/door-1/commands`                           | cloud → Pi | a command (QoS 1)                          |
| `garage/door-1/snapshots`                          | cloud → Pi | a snapshot request (QoS 1)                 |
| `garage/door-1/live`                               | cloud → Pi | start or keep up live video (QoS 1)        |
| `garage/door-1/acks`                               | Pi → cloud | the result of each command                 |
| `garage/door-1/timings`                            | Pi → cloud | per-hop latency of each press (session 11) |
| `garage/door-1/wan`                                | Pi → cloud | each stretch the connection was down, once it's back (v2) |
| `garage/door-1/moves`                              | Pi → cloud | each time the door reaches an end, with its travel time (session 15) |
| `garage/door-1/detections`                         | Pi → cloud | a cat seen by the night watch, with its photo (session 16) |
| `garage/door-1/config`                             | cloud → Pi | the home-access allow-list and the night watch's settings, retained (sessions 14, 16) |
| `garage/door-1/audit`                              | Pi → cloud | each tap over home Wi-Fi, once it's back (session 14) |
| `$aws/things/garage-door-1/shadow/update`          | Pi → cloud | door state, as `reported` only             |
| `$aws/things/garage-door-1/shadow/get`             | Pi → cloud | once after each daemon start (see below)   |
| `.../shadow/get/accepted`, `get/rejected`, `update/rejected` | cloud → Pi | replies to the two above        |

The Pi never subscribes to `shadow/update/delta` and its policy doesn't allow it to. Commands are short-lived messages, not desired state: a `desired: open` left in the shadow would open the door whenever the Pi reconnected. The Pi also clears `desired` every time it connects.

## Command

```json
{"id": "c-01JF3...", "intent": "close", "issued_at": 1765300000.123, "ttl": 10, "source": "app",
 "api_at": 1765300000.071}
```

| Field       | Rule                                                                                          |
| ----------- | --------------------------------------------------------------------------------------------- |
| `id`        | 1-64 chars of `A-Z a-z 0-9 _ . : -`; unique per command                                       |
| `intent`    | `open`, `close`, `stop` or `press`                                                            |
| `issued_at` | unix time in **seconds** (a float is fine)                                                    |
| `ttl`       | optional, default 10; capped at `command_max_ttl_s` (10)                                      |
| `source`    | optional, default `app`; recorded as who moved the door, e.g. `app (Safwan)`                  |
| `api_at`    | optional: when API Gateway received the request (unix s); only used for the latency metrics   |
| `confirm_motion` | optional, `true` only: the app's "Press anyway" after a `moving` ack (below); ignored unless `source` is `app (<name>)` |

The Pi drops a command, without touching the relay, when:

- it's older than its ttl (`expired`);
- `issued_at` is more than 2 s in the future (`future`; usually a clock problem, or milliseconds instead of seconds);
- its `id` was already seen (QoS 1 can deliver twice, and a repeated `stop` would press the button again);
- it's malformed (`invalid`).

Everything else goes to the controller, which applies the door rules (no press while moving except `stop`, `open` when open does nothing, 3 s cooldown, ...).

## Snapshot request

```json
{"id": "s-1796944125809-e8176b4c", "issued_at": 1765300000.123, "ttl": 10,
 "upload_url": "https://garaged-snapshots-<account>.s3.ca-central-1.amazonaws.com/door-1/s-....jpg?X-Amz-..."}
```

The API Lambda presigns a 60 s S3 PUT for `door-1/<id>.jpg` and sends it here, so the Pi never holds AWS credentials. `id`, `issued_at` and `ttl` follow the command rules above (expired, future and duplicate requests take no photo). `upload_url` must be `https` on a `*.amazonaws.com` host, or the request is dropped as `invalid`; the Pi never sends a photo anywhere else, and logs only the URL's host and path (the query holds a signature and session token).

The Pi takes the photo (1296x972 JPEG; since v2 the next frame of the always-on camera, about 0.2 s; with `camera_always_on = false`, 1-2 s including a 1 s auto-exposure settle), keeps a copy in `/var/lib/garaged/snapshots` (newest 100), and PUTs it with `Content-Type: image/jpeg` (signed into the URL). This runs on its own thread, so a slow camera or upload never delays a `stop`. One snapshot at a time: a second request while one is in progress gets `busy`. A snapshot never touches the relay.

## Live video request

```json
{"id": "l-1797447867982-783052a0", "issued_at": 1765300000.123, "ttl": 10,
 "action": "start", "source": "app (Mom)"}
```

`action` is `start` (a tap in the app: acked with `starting` or `streaming`, and it resets the 10-minute limit) or `renew` (the app is still showing live video: not acked). `id`, `issued_at` and `ttl` follow the command rules. The Pi only subscribes to this topic when live video is configured. Video itself never goes over MQTT; see [live.md](live.md).

## Ack

```json
{"id": "c-01JF3...", "ok": true, "code": "pressed", "message": "closing", "state": "CLOSING",
 "received_at": 1765300000.201, "done_at": 1765300000.604}
```

The IoT rule `garaged_acks_to_audit` copies every ack with an `id` into the audit table next to its command, which is how `GET /doors/1/commands/{id}` shows the result ([api.md](api.md)).

`code` is the controller's (`pressed`, `noop`, `refused`, `paused`, `moving`, `no_camera`, `invalid`) or the link's (`expired`, `future`). A snapshot's ack has `uploaded`, `busy`, `camera_error` or `upload_failed`, and on success also `bytes`, `capture_ms` and `upload_ms`. A live `start` is acked `starting` or `streaming` (a camera or helper failure shows later in `garagectl live status` and the journal). Duplicates get no second ack. A message too broken to read an `id` from gets an ack with `"id": null`. `done_at - received_at` includes the 400 ms relay pulse.

`moving` and `no_camera` (v2, [v2.md](v2.md) section 1): a `press` while the door is `PARTIAL` or `FAULT` first asks the camera whether the door is moving (someone may have just started it with the wall button, which the reeds can't see). The ack then carries `motion_check` (`still`, `moving`, `unavailable`, or `skipped` when the app confirmed), `motion_check_ms` and the scores in `motion`:

```json
{"id": "c-...", "ok": false, "code": "moving", "message": "the door looks like it's moving, so the button wasn't pressed",
 "state": "PARTIAL", "motion_check": "moving", "motion_check_ms": 13.6,
 "motion": {"blur": 0.71, "travel": 0.88, "lag_px": -2.5, "gap_s": 0.6, "reason": "blur+travel"}, ...}
```

| who | camera says moving | camera unavailable |
| --- | --- | --- |
| app | `moving` (the app asks "Press anyway?" and resends with `confirm_motion`) | `pressed`, message says the camera couldn't check |
| voice, Google | `moving` | `no_camera` (decision D1) |
| `garagectl` on the Pi | presses (the person is there) | presses |

At an end (`CLOSED`, `OPEN`) nothing is checked. `motion_check = false` in the config turns the check off.

`paused`: the door reversed by itself on its way down (photo eye, something in the way), so the Pi refuses `close` and `press` by voice: any `source` other than `app (<name>)`, so voice keys, Google Home and anything new. The app is exempt because the person can check the live camera before closing, and its press clears the pause. So does operating the door locally: the wall button or a remote (any move the reeds see that isn't ours), or `garagectl` on the Pi. `open` and `stop` always work. The shadow shows `close_paused: true` meanwhile, and a restart keeps the pause while the door is still where the reversal left it.

## Timings

After each command that pressed the relay, one message on `garage/door-1/timings`, sent once the door's reed lets go (or right away for a `stop`, or after 5 s if the door never moved):

```json
{"id": "c-01JF3...", "intent": "close", "lambda_ms": 57, "mqtt_ms": 92.5, "pi_ms": 0.3,
 "motion_ms": 164.7, "tap_to_relay_ms": 149.8, "tap_to_motion_ms": 314.5}
```

A press checked by the camera adds `motion_check` and `motion_check_ms`; a press the camera refused (`moving`, `no_camera`) still sends a timings message with just those two, for the `MotionCheckMs` metric. A hop whose two timestamps aren't both known is left out. IoT rules turn each into a CloudWatch metric: see [observability.md](observability.md). The policy allows the Pi to publish here; **apply Terraform before deploying a Pi that publishes it**, or IoT Core drops the connection.

## Shadow

```json
{"state": {"reported": {
  "state": "OPEN", "state_since": 1765296400.0, "source": "local", "reason": "arrived",
  "reeds": {"closed": false, "open": true}, "hardware": "real", "version": "0.7.0",
  "close_paused": false,
  "health": {"cpu_c": 27.1, "wifi_dbm": -42, "wifi_drops_24h": 0, "wifi_drops": 0,
             "uptime_s": 169733, "mqtt_connects": 1, "camera_fps": 5.0, "camera_restarts": 0},
  "reported_at": 1765300000.0
}}}
```

Sent on every state change, on every (re)connect, and every `heartbeat_s` (5 min) even when nothing changed, so a stale `reported_at` means the Pi is offline. `fault` appears only in `FAULT`. `health` is the Pi's own readings ([observability.md](observability.md)); a reading the Pi can't take is left out. `camera_fps` (0 when the always-on camera isn't delivering frames) and `camera_restarts` (pipeline restarts since garaged started) come from v2's always-on camera.

## WAN log

While the MQTT connection is down, the Pi pings its router every 30 s. Once it's back, each outage goes up on `garage/door-1/wan`, and the rule `garaged_wan_to_history` stores it in `garaged-history` (key `door-1#wan`, sort key the start in unix ms, no expiry):

```json
{"down_at": 1797700000.0, "up_at": 1797700420.5, "down_s": 420.5, "reason": "keepalive timeout",
 "pings": 14, "router_ok": 14, "wifi_drops": 0, "restarted": false}
```

`router_ok == pings`: the house network was fine and the internet (or AWS) wasn't, the case a LAN fallback would cover. `router_ok == 0`: the Wi-Fi or the router was down too. `restarted: true`: garaged stopped mid-outage (it's closed at the last ping). A first connect more than 30 s after garaged starts counts too (reason `no connection since garaged started`). Outages wait in `/var/lib/garaged/wan.json` until published. Code: [device/garaged/wan.py](../device/garaged/wan.py).

## Moves (session 15)

One message each time the door reaches an end, whoever moved it, stored by the rule `garaged_moves_to_history` in `garaged-history` (key `door-1#move`, sort key `at` in unix ms, no expiry):

```json
{"at": 1797700000.0, "dir": "up", "result": "arrived", "travel_s": 12.851, "source": "app", "cpu_c": 31.2, "version": "0.10.0"}
```

`travel_s` is only there after a full end-to-end run: seconds from one reed letting go to the other closing. `result` is `arrived`, or `travel_timeout` when the door didn't reach an end within 18.5 s. `source` is only the kind (`app`, `voice`, `google`, `local`, `cli`), never a name. A reversal isn't a move. Offline, the message waits in memory for the connection; with the clock not set yet, it isn't sent. The alerts Lambda adds `outdoor_c` later. What it's for: [maintenance.md](maintenance.md).

## Home access (session 14)

Only with `lan_socket` set in the Pi's config: IoT Core drops a connection that subscribes to a topic its policy doesn't allow, so the Pi asks for `config` only when configured. Design and runbook: [lan.md](lan.md).

**`config`, cloud → Pi, retained.** The allow-list, published by the API Lambda on every change and by the alerts Lambda daily. The Pi gets it on every subscribe. People removed, or without a LAN key, aren't on it.

```json
{"v": 1, "door": "1", "rp_id": "d2kcrt1ymeqae1.cloudfront.net", "origin": "https://d2kcrt1ymeqae1.cloudfront.net",
 "published_at": 1797800000.0,
 "people": [{"sub": "...", "name": "Mom", "role": "family", "status": "active",
             "keys": [{"id": "<credential id, base64url>", "spki": "<public key, base64url DER>", "label": "iPhone app"}]}]}
```

**`audit`, Pi → cloud.** One message per LAN command, from the queue on the Pi, QoS 1, kept until acknowledged. The rules `garaged_lan_audit_cmd` and `garaged_lan_audit_ack` write the `cmd` and `ack` items to the audit table (ids start `h-`):

```json
{"id": "h-Xj3...", "intent": "open", "actor": "Mom", "person": "<sub>", "key": "<credential id>",
 "source": "app (Mom, at home)", "via": "lan", "api_at": 1797800100.2, "received_at": 1797800100.2,
 "done_at": 1797800100.6, "ok": true, "code": "pressed", "message": "opening", "state": "OPENING", "approx": false}
```

**`lan` in the shadow:** `{"ip": "192.168.12.21", "port": 4443, "fingerprint": "7B:B8:...", "host": "garage.local", "acl": {"present": true, "fresh": true, "age_s": 3600, "max_age_s": 604800, "people": 2, "keys": 3}, "queued": 0}`. Without garaged-lan running there's no address or fingerprint, so the app can't try.

## Detections (session 16)

One message per cat visit, checked by garaged before it goes out, 120 KB at most (IoT Core takes 128 KB). `id` is `d-` and the time in unix ms; `jpeg` is a 640x480 photo, base64, with the cat boxed:

```json
{"id": "d-1798095600123", "at": 1798095600.123, "kind": "cat", "score": 0.81, "model": "yolo26s-coco-640", "jpeg": "/9j/4AAQ..."}
```

The rule `garaged_detections_to_alerts` hands it to the alerts Lambda ([vision.md](vision.md)). garaged sends a day's messages again after a restart, and the Lambda ignores an `id` it knows. The rule has no error log on purpose: it would copy the photo into CloudWatch. **Apply Terraform before setting `vision_model` on the Pi**: its policy must allow this topic first.

The hours come back in `config`, as `"vision": {"hours": ["02:00-04:00", "22:00-06:00"]}`: those of everyone with cat alerts on, without names (garage time, past midnight allowed). An empty list means don't look. Without that part, the Pi keeps the hours it has; at first it has none. They need `lan_socket`, like the rest of `config`.

`vision` in the shadow's `health`: `{"state": "waiting", "looks": 121, "cats": 0, "since": 1798095600, "ms": 360, "model": "yolo26s-coco-640"}`. `state` is `off`, `waiting` (for its hours), `watching`, `error` (with `error`) or `stopped` (no news from garaged-vision for 5 minutes).

## Lifecycle events

IoT Core's own lifecycle events (`$aws/events/presence/connected|disconnected/garage-door-1`) are copied by the rule `garaged_presence` into the settings table, for offline detection.

**Restarts keep `state_since`.** After the daemon starts it reads the shadow once, before reporting anything. If the door is resting at the same end the shadow says (`CLOSED` or `OPEN`) and nothing has moved since boot, it keeps the shadow's `state_since`, `source` and `reason`, so a restart doesn't reset the open-too-long clock. Otherwise (door moved, part-way, no shadow yet, or no reply in 5 s) it starts fresh. A part-way door always starts fresh: after a restart it is `UNKNOWN` for 18.5 s before it becomes `PARTIAL`.

## Testing from the IoT console

AWS console → IoT Core → **MQTT test client**:

1. Subscribe to `garage/door-1/acks` and `$aws/things/garage-door-1/shadow/update/accepted`.
2. Get the time in seconds: `date +%s` (Git Bash) or `[DateTimeOffset]::UtcNow.ToUnixTimeSeconds()` (PowerShell).
3. Publish to `garage/door-1/commands`, within 10 s:
   `{"id": "test-1", "intent": "open", "issued_at": <that number>, "ttl": 10}`
4. On the Pi: `journalctl -u garaged -f` shows `cloud: command test-1 open ...` and `fake relay: would press the door button`.
5. Publish it again with a new `id` and an old `issued_at`: the ack says `expired` and nothing is pressed.
