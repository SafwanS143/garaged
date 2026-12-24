# Night watch: cats in the garage

At night the Pi looks for a cat in the camera's picture, and sends one notification with a photo to everyone who asked for it. The model is a stock one, trained on everyday photos (COCO), and runs on the Pi itself. The door never depends on any of this.

Tested on this garage's own frames: it finds a cat that is in full view and not far off, and it had no false alarms. It misses small, distant or half-hidden ones. The camera sees about 35% of the floor, so a cat along a wall or under a car is out of sight anyway.

## How a cat becomes a notification

```mermaid
flowchart LR
  C[camera, 5 fps] --> R[frame ring] --> V[garaged-vision<br/>looks for a cat]
  V -->|outbox file| G[garaged] -->|MQTT detections| I[IoT rule] --> L[garaged-alerts Lambda]
  L --> S[(S3 photo, 7 days)]
  L --> E[(activity log)]
  L --> P[push to whoever<br/>wants it at this hour]
```

1. **When it looks.** Only during someone's hours (see [below](#who-gets-them)). Movement in the picture wakes it: two looks a second at most, until 5 s after the last movement. With nothing moving it still looks once a minute, for a cat that lay down before the hours began. A fixed interval of a few minutes would miss most cats that only walk through.
2. **What counts.** A cat scoring 0.5 or more in 2 of 3 looks in a row. That starts a visit, and the visit lasts until no cat has been seen for 2 minutes. One visit is one message. A cat that is still there when another person's hours begin counts as a new visit, so they hear of it too.
3. **What it leaves alone.** It doesn't look while the door moves, and looks only every 10 s while someone watches live video.
4. **In the cloud.** The photo is stored for 7 days and the visit goes into Activity. The people whose hours it is get "Cat in the garage", each at most once per their own cooldown. Visits inside a cooldown are still in Activity.

If the internet is down, the message waits on the Pi for up to a day. One older than 30 minutes when it arrives goes into Activity without a notification.

### Who gets them

Nobody, until they turn it on. Under Settings > Cat alerts, everyone has their own switch, their own hours (02:00-04:00 at first) and their own "at most one every" (30 minutes at first). They arrive on that person's phones that have door alerts on.

The Pi watches during anyone's hours, and not at all if nobody has it on. It gets the hours, without names, over MQTT within seconds, on the same retained topic as the home-access list. The cloud decides whom to tell, in the garage's time zone (Terraform variable `garage_tz`). Restricting or removing someone takes their hours with it.

## The model

YOLO26s from Ultralytics with its stock COCO weights, exported to NCNN at 640x480. Each look runs it twice: on the whole frame, and on the visible floor at full resolution, where a cat is 1.5 times bigger. The contrast is stretched first, because infrared frames are flat. Its boxes for cats, dogs, people, birds, bears and teddy bears are logged on the Pi for later training; only cats alert.

### Speed on the Pi 5

One 640x480 frame unless noted, median, door software running alongside:

| Model | Runtime | 2 threads | 4 threads |
| --- | --- | --- | --- |
| YOLO26n, 320 input | ONNX Runtime | 31 ms | 25 ms |
| YOLO26n, 320 input | NCNN | 15 ms | 14 ms |
| YOLO26n | ONNX Runtime | 130 ms (7.7 fps) | 112 ms (8.9 fps) |
| YOLO26n | NCNN | 61 ms (16 fps) | 56 ms (18 fps) |
| **YOLO26s (used)** | **NCNN** | **170 ms (5.9 fps)** | 153 ms with 3 threads |
| YOLO26m | NCNN | 475 ms (2.1 fps) | 423 ms with 3 threads |

NCNN is about twice as fast as ONNX Runtime. The plan was the nano model; the small one was chosen because it finds clearly more cats here and there is time to spare at two looks a second. Reproduce with `ml/bench.py`.

### Load

The real program on the Pi for 45 s, under the service's sandbox and limits, with movement forced on all the time (the worst case):

| | |
| --- | --- |
| One look (two passes) | about 360 ms |
| CPU | 1.1 of the 4 cores (limit: 2) |
| Memory | 210 MB (limit: 400 MB) |
| CPU temperature | 34 → 43 °C, never throttled |
| Camera meanwhile | 5.0 fps, unchanged |

Outside the hours it costs nothing beyond the frame collector.

With live video on at the same time, looks drop to one every 10 s. Measured for 25 s on Dec 23, again with movement forced on: the video stayed at 14.8-15.0 fps, the same as without the night watch, with the whole Pi at 29% of one core and 41 °C.

### How well it sees

Measured with `ml/evaluate.py` on frames the Pi collected on Dec 20-22:

| Test | Result |
| --- | --- |
| Real cats: 7 frames from 3 visits | found in 5 frames and all 3 visits, scores 0.72-0.90 |
| Real frames without a cat: 167 | no false alarm; the highest score was 0.41, a person's head |
| Photos of cats pasted onto empty frames, 220 px long (the size of the real ones) | 62% of 88 found |
| The same, 150 px long | 36% of 88 found |
| Empty frames a minute apart: 718 pairs | 2 would have woken the watch for nothing |

Seven frames is a small sample, and pasted photos only approximate a real cat in infrared light, so read these as "works for a clear view", not as a success rate. The two missed real frames: a cat being picked up, and one the model called a dog (0.54) over a cat (0.43). All the cats collected so far came before midnight; none between 02:00 and 04:00.

## Weights

They are not in git. `device/garaged/model.sha256` pins them, and the Pi refuses to load any other file. `scripts/deploy.sh` copies them from `ml/weights/`, or downloads them from the release `vision-yolo26s-1`. To make them again:

```bash
python -m venv .venv-ml && .venv-ml/bin/pip install -r ml/requirements.txt
.venv-ml/bin/python ml/export.py     # writes ml/weights/yolo26s-coco-640.{param,bin}
```

To change the model: export it, benchmark it, run `ml/evaluate.py`, update `model.sha256` and `vision_model`, and publish a new release.

Ultralytics' code and weights are AGPL-3.0, and so is this repository.

## On the Pi

| | |
| --- | --- |
| Turn on | `vision_model` in `/etc/garaged/garaged.toml` (unset = off), then restart `garaged-vision` |
| What it saw | `/var/lib/garaged-vision/detections/<day>.jsonl` |
| Is it working | the app: Settings > Device health > Night watch; or `/var/lib/garaged-vision/status.json` |
| Code | [detect.py](../device/garaged/detect.py) (model), [watch.py](../device/garaged/watch.py) (when to look, what counts), [sightings.py](../device/garaged/sightings.py) (messages), [cats.go](../api/internal/api/cats.go) (cloud) |

`garaged-vision` has no network and can't reach the door controls. It leaves messages in a folder; `garaged` checks each one and publishes it. If the model is missing or fails, the night watch stops with an error in Device health, and the frame collector and the door carry on.

**To test it at night:** turn on your cat alerts with hours that include now, close the app (live video slows the looks down), turn the lights off, and use a real cat, or a photo of one on a lit tablet. Printed photos can be almost invisible in infrared light.
