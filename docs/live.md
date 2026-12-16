# Live video

The app shows live video from the garage camera: H.264 at 960x720, 15 fps (down to 10 in the dark), over WebRTC. It starts when the app opens and stops soon after it closes.

## How it works

```mermaid
sequenceDiagram
  participant App as Phone (PWA)
  participant API as API Gateway + Lambda
  participant IoT as IoT Core
  participant Pi as Pi (garaged + garaged-live)
  participant KVS as Kinesis Video Streams<br/>signalling + TURN
  App->>API: POST /doors/1/live
  API->>IoT: garage/door-1/live {"action": "start"}
  API-->>App: signed viewer URL + STUN/TURN servers
  IoT->>Pi: start
  Pi->>KVS: connect as master (outbound WebSocket)
  App->>KVS: connect as viewer, send SDP offer
  KVS->>Pi: offer
  Pi->>KVS: SDP answer + ICE candidates
  KVS->>App: answer + candidates
  Pi-->>App: H.264 over SRTP: direct, or through TURN
  loop every 25 s while on screen
    App->>API: POST /doors/1/live {"renew": true}
    API->>IoT: {"action": "renew"}
  end
```

- **Signalling and relay are AWS's** (Kinesis Video Streams with WebRTC). The Pi only connects out, the same as to IoT Core, so the house still has no open ports. Video goes peer to peer when the networks allow it and through KVS's TURN relay when they don't (common on cellular).
- **The Pi owns the camera.** garaged runs picamera2 in video mode: the lores stream (960x720 YUV) goes to libx264 in software (the Pi 5 has no hardware H.264 encoder), and the main stream (1296x972) stays available, so a snapshot taken while streaming comes straight from the running camera. The encoded frames go down a pipe to `garaged-live`, a small Go program ([device/live](../device/live)) built on [Pion WebRTC](https://github.com/pion/webrtc), which is the channel's master.
- **When it stops.** The first of: 60 s without a start or renew (the app was closed or lost its connection); 20 s after the last viewer disconnected; 10 minutes after the last *tap* (renewals alone don't keep it going, so a phone left open on a counter doesn't stream all day). A new tap starts a new 10 minutes. The app also stops watching when it goes to the background and starts again when it comes back.
- **New viewers get a picture straight away.** When a phone connects (or reports lost packets) the helper asks the encoder for a keyframe, and each phone gets nothing until its first keyframe, so the first picture is whole rather than grey smears. Otherwise there's a keyframe every 2 s.

## Credentials and permissions

| Who | Gets | Can |
| --- | --- | --- |
| The Pi | Short-lived AWS credentials (1 h) from the [IoT credentials provider](https://docs.aws.amazon.com/iot/latest/developerguide/authorizing-direct-aws.html), in exchange for its existing device certificate. No new secret on the Pi. | Be the master of the channel named after its own thing (`${credentials-iot:ThingName}` in the role policy, filled in by AWS from the certificate). Nothing else. |
| The Lambda | Its role | Look up the channel's endpoints and TURN servers, and sign a viewer URL for it. |
| A phone | A WebSocket URL signed by the Lambda: one channel, one client id, viewer only, valid 60 s | Join as a viewer. Signed-in people only: a voice key gets 403, so a key on a lost phone is never a camera. |

The Pi caches the channel's ARN and endpoints (`/var/lib/garaged/live-channel.json`) and its current credentials (`live-credentials.json`, mode 0600, garaged only) so a viewing soon after the last one starts in ~0.5 s instead of ~2 s. A start that can't reach signalling drops both and looks them up again.

Each tap is one entry in the audit log (`intent: "live"`), and the activity log shows it as "Watched live". Renewals aren't logged.

## Cost

Kinesis Video Streams WebRTC pricing (US East; ca-central-1 is listed with the same pricing dimensions):

| | Price | Family use |
| --- | --- | --- |
| Signalling channel | US$0.03 per channel per month it's used | US$0.03 |
| Signalling messages | US$2.25 per million | ~25 a viewing: well under US$0.01 |
| TURN relay | US$0.12 per 1,000 minutes, only when relayed | 300 relayed minutes a month: ~US$0.04 |

So a few cents a month. The video itself is free when it goes peer to peer, and there's no KVS storage (no recording).

## Measured (Dec 16, 2026, Pi at the opener)

- **Pi load while streaming:** garaged (camera + libx264) ~20% of one core, about 5% of the whole Pi; garaged-live ~1%. CPU temperature 28.5 → 29 °C over a 30 s stream. Memory: garaged +~25 MB (125 → 150 MB RSS), helper ~18 MB; 1.6 GB of 2 GB still available.
- **Stream:** 15.0 fps, ~1.2 Mbit/s, constrained baseline H.264; Chrome reported 0 frames dropped, 0 packets lost and a 55 ms jitter buffer on the home network. Through the TURN relay: 15 fps, ~1.18 Mbit/s.
- **Start-up:** helper connected to signalling 0.3-0.7 s after the start message (with the caches; ~1.3-2 s without). Phone on home Wi-Fi: connected 100 ms after the Pi's answer. API `POST /live`: 70-120 ms.

## Testing without a phone

`device/live/cmd/live-check` uses a normal AWS profile (no Cognito):

```bash
cd device/live && go build -o build/live-check ./cmd/live-check
ssh garage garagectl live start              # as the Lambda's MQTT message would
./build/live-check view -seconds 20          # time to first frame, fps, bitrate, route
./build/live-check view -relay -out clip.h264  # force the TURN path and save the video
./build/live-check sign                      # what POST /live returns, to drive a browser by hand
```

`garagectl live status` on the Pi shows whether it's streaming, viewers, frames sent and the last error.

## Troubleshooting

- **"Live video didn't start", Pi log `garaged-live ... is missing`:** run `scripts/deploy.sh` (it cross-compiles and installs the helper; needs Go on the laptop).
- **Helper logs `IoT credentials provider said 403`:** the IoT policy needs `iot:AssumeRoleWithCertificate` on the role alias, and the role must trust `credentials.iot.amazonaws.com` (both in Terraform: [live.tf](../infra/main/live.tf), [iot.tf](../infra/main/iot.tf)).
- **`live: no video frames for 6 s`:** the camera or encoder stopped; garaged stops the stream and the next tap starts it fresh. (The first time this happened it was picamera2 0.3.39's keyframe request, which PyAV 14 rejects; [real.py](../device/garaged/real.py) works around it.)
- **Order when changing topics:** apply Terraform (the IoT policy) before deploying a Pi that subscribes to a new topic, or IoT Core drops the Pi's connection. garaged only subscribes to `<prefix>/live` when `live_credentials_endpoint` is set.
