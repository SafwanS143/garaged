# Observability

What the system measures about itself, where to see it, and what pages you. Terraform: [infra/main/observability.tf](../infra/main/observability.tf). Dashboard: CloudWatch → Dashboards → `garaged` (`terraform output dashboard_url`).

## Latency, hop by hop

Every press the Pi carries out is timed from the moment API Gateway received the request to the moment the door's reed switch lets go (the door is moving). The API Lambda puts `api_at` (API Gateway's request time) in the command; the Pi adds its own timestamps and publishes one message per press on `garage/door-1/timings`:

```json
{"id": "c-1797558431183-b682ed6f", "intent": "close",
 "lambda_ms": 57, "mqtt_ms": 92.5, "pi_ms": 0.3, "motion_ms": 164.7,
 "tap_to_relay_ms": 149.8, "tap_to_motion_ms": 314.5}
```

| Metric (namespace `garaged`) | From → to | What it includes |
| --- | --- | --- |
| `LambdaMs` | API Gateway in → command published | auth (token or JWT), rate-limit + audit write, Lambda cold start |
| `MqttMs` | published → Pi receives | IoT Core, the internet, the house Wi-Fi |
| `PiMs` | Pi receives → relay closes | garaged's checks (well under 1 ms) |
| `MotionMs` | relay closes → reed lets go | the opener starting up, and debounce-free reed timing |
| `TapToRelayMs` | API in → relay | every press, `stop` included |
| `TapToMotionMs` | API in → door moving | **the one that matters** (target: p95 < 1500 ms); open/close from an end only |
| `MotionCheckMs` | the Pi's camera check before a press while part-way | reading two frames from the ring and the check itself; budget 50 ms (13-14 ms measured Dec 20). Only has data in hours with such a press |

Home access ([lan.md](lan.md)) adds two metrics from the app's readiness probe: `LanProbeOk` (1 for each phone that reached the Pi directly over home Wi-Fi, at most every 10 minutes while the app is open on the cloud path) and `LanProbeMs` (how long, up to the Pi's hello). Only successes are reported: a phone away from home can't tell its failure from a broken fallback. Device health shows the last one; a week with none is a warning. Taps over home Wi-Fi aren't in the hop metrics (they never touch AWS); garaged-lan logs each one's time to the relay.

The phone's own trip to API Gateway (cellular, DNS, TLS) isn't in these: it happens before AWS sees the request. Clock skew between the Pi (NTP) and AWS is a few ms.

A press that doesn't move the door (relay not wired, opener unplugged) still reports the hops it has, without `motion_ms`. A `stop` reports at once (the door is already moving). Presses from `garagectl` on the Pi aren't timed (they don't come through the cloud), and neither are console test commands without `api_at` (no `lambda_ms` / `tap_to_*`).

How it gets to CloudWatch: one IoT rule per hop (`garaged_hop_*`) with a `cloudwatch_metric` action, so no Lambda is involved. Each rule's `WHERE NOT isUndefined(...)` skips a hop the message doesn't have. The Pi also logs every message: `journalctl -u garaged | grep timings`.

### Results

Every open and close from the first ten days, Dec 17-27, from the Pi's log (medians, ms):

| | Presses | Lambda | MQTT | Relay to motion | Tap to motion | Slowest |
| --- | --- | --- | --- | --- | --- | --- |
| Warm Lambda | 13 | 25 | 115 | 178 | **378** | 2,093 |
| Cold Lambda | 6 | 756 | 132 | 479 | **1,358** | 1,555 |
| All | 19 | 29 | 128 | 460 | **655** | 2,093 |

- p95 is 1,609 ms, just over the 1,500 ms target: 17 of the 19 were under it. With so few presses, p95 is close to the slowest one.
- The slowest press was one slow MQTT delivery (1,604 ms, usually about 120). The other one over the target was a cold start.
- An opening takes about 480 ms from the relay closing to the reed letting go, a closing about 170 ms. That's the opener, not the software.
- Cold starts stay as they are: a door that starts moving in 1.4 s after a quiet spell isn't worth paying for provisioned concurrency (~US$2 a month, ten times the rest of the bill).

## The Pi's health

Every shadow report (state changes and the 5-minute heartbeat) carries:

```json
"health": {"cpu_c": 27.1, "wifi_dbm": -42, "wifi_drops_24h": 0, "wifi_drops": 0,
           "uptime_s": 169733, "mqtt_connects": 1, "camera_fps": 5.0, "camera_restarts": 0},
"close_paused": false
```

From /sys and /proc ([device/garaged/health.py](../device/garaged/health.py)): CPU temperature, Wi-Fi signal (`/proc/net/wireless`), Wi-Fi drops counted from the interface's carrier changes (since garaged started, and in the last 24 h), uptime, and MQTT (re)connects. Also the always-on camera's frame rate (0 = no frames; about 5 idle, 10-15 while someone watches live) and its pipeline restarts. The app shows them to admins under Settings → Device health.

The Pi also logs each stretch its cloud connection was down, with whether the router answered pings meanwhile, and uploads it on reconnect to `garaged-history` (the WAN log, [iot.md](iot.md#wan-log)). After a few weeks it says how often a LAN path would have helped.

The alerts Lambda, which already reads the shadow every 5 minutes, turns them into metrics (embedded metric format: a JSON log line, no API calls): `PiOnline` (1/0), `CpuTempC`, `WifiDbm`, `WifiDrops24h`, all with dimension `Door=1`. The Pi's readings are only emitted while it's online, so the graph never shows an old reading as current.

Once a day it also checks the door's travel times and emits `TravelUpS`, `TravelDownS` and `OutdoorC`, stamped 12:00 UTC of the day they describe ([maintenance.md](maintenance.md)). CloudWatch can take 2 hours to show a point that old, and up to 48 hours for one over a day old.

## Offline detection

IoT Core publishes a lifecycle event whenever the Pi's MQTT connection opens or drops (a dead connection is noticed within ~45 s: keepalive 30 s). The IoT rule `garaged_presence` stores the latest one in the settings table (`door-1#presence`). Every 5 minutes the alerts Lambda ([api/internal/api/link.go](../api/internal/api/link.go)) decides:

- **offline** if the last event is `disconnected`, at least 5 minutes old, and the Pi hasn't reported since (lifecycle events can arrive out of order); or if the last report is older than 11 minutes (connected but garaged isn't reporting);
- otherwise **online**.

A change is claimed in DynamoDB (`door-1#link`, compare-and-swap) and pushed once to the **admins'** phones: "Garage controller is offline" / "back online (it was offline for 14 min)". Family members don't get it: they can't fix a Pi. So the push arrives 5-10 minutes after the Pi drops.

A garaged restart or a reboot (back on AWS in ~30-80 s) stays under the 5 minutes and alerts nobody.

## Alarms (email)

SNS topic `garaged-alarms`, email to `alarm_email` (set in the untracked `infra/main/terraform.tfvars`; confirm the subscription from the first email).

| Alarm | Fires when |
| --- | --- |
| `garaged-pi-offline` | `PiOnline` is 0 (also sends OK when it's back) |
| `garaged-checks-not-running` | the alerts Lambda hasn't run for 15 min (then nothing else can alert) |
| `garaged-checks-failing` | the alerts Lambda failed twice in a row |
| `garaged-wifi-drops` | more than 3 Wi-Fi drops in 24 h |
| `garaged-pi-cold` | CPU under 3 °C (the Pi runs ~20 °C above the garage air; it's specified down to 0 °C ambient) |
| `garaged-pi-failures` | the Pi dropped a command (`expired`, `future`, `invalid`) or a snapshot failed |
| `garaged-api-errors` | 2+ API 5xx answers in 5 min |

The same topic carries one email that isn't an alarm: the alerts Lambda sends it when the door has slowed down ([maintenance.md](maintenance.md)).

### Testing the offline alarm

Turning off Wi-Fi doesn't test it well: the Wi-Fi watchdog turns the radio back on after 3 minutes. Instead:

```bash
ssh garage sudo systemctl stop garaged      # the relay pin is driven low by ExecStopPost
# wait ~10 min: admin push "Garage controller is offline", then the email
ssh garage sudo systemctl start garaged     # push "back online", alarm OK email
```

The wall button and remotes keep working throughout.

**Tested Dec 19, 2026** (garaged stopped at 23:27:13, door CLOSED, relay pin low the whole time):

| | Time | After the stop |
| --- | --- | --- |
| Admin push "Garage controller is offline" | 23:34:18 | 7 min 5 s |
| `garaged-pi-offline` → ALARM, email | 23:35:15 | 8 min 2 s |
| garaged started again (cloud connected, `state_since` kept) | 23:35:51 | |
| Admin push "back online" | 23:39:18 | 3 min 27 s after the start |
| `garaged-pi-offline` → OK, email | 23:40:15 | 4 min 24 s after the start |

Both pushes reached the owner's iPhone and the alarm email arrived. The push is ~1 minute ahead of the email because the alerts Lambda decides offline itself (last `disconnected` event at least 5 min old), while the alarm waits for the 5-minute `PiOnline` datapoint.

## Cost

Within CloudWatch's always-free tier: 10 custom metrics, 10 alarms (7 used), 3 dashboards (1 used), 1,000 SNS emails a month. Custom metrics are billed per hour they have data, and the six latency metrics only have data in the hours someone pressed the door, so even counted they're a fraction of a metric each. The IoT rules run a handful of times a day (US$0.15 per million). The three daily maintenance metrics have data one hour in 24: about US$0.04 a month at the paid rate.
