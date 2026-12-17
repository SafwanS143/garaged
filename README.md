# garaged

Remote control and monitoring for a standard garage door opener, built on a Raspberry Pi 5 and AWS IoT Core.

`garaged` adds phone, voice and remote control to an existing opener without replacing it. A relay wired in parallel with the wall button presses it, reed switches report the door's real position, and a camera provides snapshots. The original wall button and remotes keep working.

> **Status:** early development. Hardware is on order; nothing here is ready to install yet.

## Features (v1)

- Open and close from a phone (PWA for iOS and Android) or from anywhere over the internet
- Voice control through Siri Shortcuts, and Google Home ("Hey Google, close the garage") with an optional spoken PIN for opening
- Door state from reed switches, confirmed after every command
- Live video in the app (WebRTC, 15 fps) and camera snapshots, with IR night vision
- No inbound ports on the home network; the Pi only makes outbound connections

## Architecture

```mermaid
flowchart LR
  subgraph Phones["Phones"]
    PWA["PWA<br/>iOS + Android"]
    SIRI["Siri<br/>iOS Shortcuts"]
    GAL["Android<br/>Routine + HTTP Shortcuts"]
  end
  subgraph AWS["AWS"]
    WEB["S3 + CloudFront<br/>PWA hosting"]
    COG["Cognito<br/>passkey login"]
    API["API Gateway<br/>HTTP API"]
    FN["Lambda<br/>authz, rate limit, audit"]
    DDB["DynamoDB<br/>device tokens, audit log"]
    IOT["IoT Core<br/>MQTT broker + shadow"]
    SNAP["S3<br/>snapshots"]
    KVS["Kinesis Video Streams<br/>WebRTC signalling + TURN"]
  end
  subgraph Garage["Garage"]
    PI["Raspberry Pi 5<br/>garaged daemon"]
    CAM["Camera<br/>OV5647, no IR filter"]
    RLY["Relay"]
    REED["Reed switches<br/>CLOSED + OPEN"]
    GDO["Opener<br/>wall-button terminals"]
  end
  PWA -->|static files| WEB
  PWA -.->|login| COG
  PWA -->|HTTPS + JWT| API
  SIRI -->|HTTPS + device token| API
  GAL -->|HTTPS + device token| API
  API --> FN
  FN --> DDB
  FN -->|publish command, 10 s TTL| IOT
  IOT <-->|MQTT over TLS, X.509 cert, outbound from Pi| PI
  PI -->|presigned PUT| SNAP
  FN -->|presigned GET URL| SNAP
  FN -.->|signed viewer URL| KVS
  PI -->|outbound WebSocket, IoT credentials provider| KVS
  PWA <-.->|live video: WebRTC, peer to peer or TURN| PI
  CAM -->|CSI| PI
  PI -->|GPIO17, 400 ms pulse| RLY
  RLY -->|dry contact| GDO
  REED -->|GPIO22 + GPIO23| PI
```

Commands are short-lived MQTT messages with a TTL, so a command sent while the Pi is offline is dropped rather than replayed later. The device shadow only carries reported state.

Live video runs only while someone is watching: the app asks the API, the API tells the Pi over MQTT, and the Pi joins a Kinesis Video Streams WebRTC channel, again connecting out only. Details and cost (a few cents a month) in [docs/live.md](docs/live.md).

If the door is left open (however it was opened: app, voice, wall button or remote), every phone with door alerts on gets a Web Push notification. A Lambda run by EventBridge Scheduler every 5 minutes reads the shadow, so the check survives Pi restarts and needs nothing on the Pi. Admins set the alert time and reminder interval in the app. Details in [docs/api.md](docs/api.md#open-too-long-alert).

## Hardware

| Part | Purpose |
| --- | --- |
| Raspberry Pi 5 | Controller and gateway |
| DFRobot Gravity Digital Relay (DFR0473) | Dry contact across the opener's wall-button terminals |
| 2 × MC-38 reed switches | Door fully closed / fully open |
| Waveshare RPi Camera (F) + Pi 5 camera cable | Snapshots (no IR filter, so it sees 850 nm at night) |
| 850 nm IR illuminator with its own power supply | Night vision; switches on by itself in the dark |

Built for a Chamberlain-built Craftsman opener (Security+ 1.0, red learn button), which accepts a simple contact closure on its wall-button terminals. Briefly jumpering terminals 1 and 2 should move the door; if it does, this approach will work. Security+ 2.0 openers (yellow learn button) need a different interface and are not supported.

## Roadmap

- [ ] Bench test relay and sensors on the Pi
- [ ] Install hardware; local `garagectl` CLI
- [x] `garaged` daemon: state machine, travel watchdog, snapshots, `garagectl` (on simulated hardware)
- [ ] AWS infrastructure in Terraform
- [ ] PWA and voice shortcuts
- [ ] Alarms and latency metrics

Later: a local-network fallback, door-state detection from the camera, and HomeKit integration.

## Safety

`garaged` never bypasses the opener's photo eyes or force-reversal system, and it never retries a close automatically. Before using remote close, confirm the photo eyes stop and reverse the door and that the door reverses on a 2×4 laid flat under it.

## Security

No credentials, certificates or keys are stored in this repository. Device certificates, tokens and Terraform state are kept out of version control.
