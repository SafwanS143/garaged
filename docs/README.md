# docs

How each part of garaged works, and why it's built that way.

- [state-machine.md](state-machine.md): how `garaged` tracks the door, which commands it accepts in each state, and the tests that cover each transition.
- [iot.md](iot.md): the MQTT link between the Pi and AWS IoT Core: topics, the command and ack formats, the shadow.
- [api.md](api.md): the HTTP API phones and voice assistants call: auth, rate limits, the audit log, measured latency.
- [live.md](live.md): live video over WebRTC (Kinesis Video Streams): how a viewing starts and stops, credentials, cost, measured load, testing without a phone.
- [voice.md](voice.md): Siri and Android shortcuts: making a key for a phone and building the shortcuts.
- [google-home.md](google-home.md): the Google Home integration: account linking, the optional PIN, setup.
- [lan.md](lan.md): the app over home Wi-Fi when the internet or AWS is down, with a runbook.
- [observability.md](observability.md): per-hop latency metrics, the Pi's health, offline detection, alarms and the dashboard.
- [maintenance.md](maintenance.md): the door's travel times, how drift is measured and when it alerts.
- [vision.md](vision.md): the night watch for cats: when it looks, the model, measured speed and accuracy, its limits.
- [security.md](security.md): the threat model (what each credential can do if stolen, and how to revoke it), the scans and their accepted findings, and the monthly cost.
- [testing.md](testing.md): running every test locally, what each layer covers, and what to update when something changes.
- [v2.md](v2.md): design notes for the always-on camera and motion check, on-device vision, predictive maintenance, and the local network fallback: the options weighed, cost and risks.
