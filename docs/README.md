# docs

Design notes, wiring diagrams and install photos.

- [state-machine.md](state-machine.md): how `garaged` tracks the door, which commands it accepts in each state, and the tests that cover each transition.
- [iot.md](iot.md): the MQTT link between the Pi and AWS IoT Core: topics, the command and ack formats, the shadow.
- [api.md](api.md): the HTTP API phones and voice assistants call: auth, rate limits, the audit log, measured latency.
- [live.md](live.md): live video over WebRTC (Kinesis Video Streams): how a viewing starts and stops, credentials, cost, measured load, testing without a phone.
