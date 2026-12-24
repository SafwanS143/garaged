# Testing

```bash
scripts/test.sh            # everything CI tests, all at once (under a minute after the first run)
scripts/test.sh api web    # just those: device api live lan web infra
```

No test talks to AWS or to the garage. The door is simulated, DynamoDB is [DynamoDB Local](https://docs.aws.amazon.com/amazondynamodb/latest/developerguide/DynamoDBLocal.html), and the rest are stand-ins. You need `device/.venv` (`pip install -e "device[dev]"`), Go, Node and, once, `cd web && npx playwright install --only-shell chromium`. The store and end-to-end tests also need Docker or Java; without either they're skipped here, but in CI a skip is a failure.

## What tests what

| Layer | Where | What it runs |
| --- | --- | --- |
| Door rules, daemon | `device/tests` | garaged on simulated hardware and a clock the test moves. `test_faults.py`: a stuck relay, a full disk, a power cut mid-write, a hung video helper |
| Cloud API | `api/internal/api` | the handlers with a fake store, and the small AWS clients against a stub of their HTTP APIs (`aws_clients_test.go`) |
| DynamoDB | `dynamo_store_test.go` | every store method on a real DynamoDB engine, with tables made from `infra/main`. It also checks each call against the Lambdas' IAM policies |
| **End to end** | `e2e_test.go` | the real API and store, the real daemon (`device/tests/pi_bridge.py`), and between them the topics, IoT policies and IoT rule SQL read from `infra/main` |
| Contracts | `contract_test.go` | the routes in the API, API Gateway, CloudFront and the app agree; each Lambda gets the settings it reads |
| Night watch | `test_watch.py`, `test_detect.py`, `test_sightings.py`, `cats_test.go` | when it looks and what counts as a cat with a scripted model, the messages, the cloud side. The real model runs only where its weights and ncnn are installed; how well it sees is measured by `ml/evaluate.py`, not tested |
| Home access | `device/lan` | WebRTC, passkeys and the gate; the socket client against garaged's real socket (Linux) |
| Live video | `device/live` | the master with a fake signalling service and a real WebRTC viewer |
| App logic | `web/src/*.test.ts` | pure functions |
| App in a browser | `web/e2e` | the production build in Chromium against a fake garage (`garage.ts`) and a fake Pi (`fake-pi.ts`): taps, sign-in, settings, opening offline, home Wi-Fi |

## When you change something

- **A bug:** write the test that fails first, then fix it. Put it in the lowest layer that can show it.
- **A field the Pi sends:** the end-to-end tests fail if an IoT rule stores a field the Pi never sends. A new field needs adding to the rule, the store and the app.
- **A `Store` or `AlertStore` method:** `TestDynamoCallsAreAllowedByIAM` fails until the method is in its list, and until the IAM policy allows what it does.
- **A topic the Pi uses:** the end-to-end tests fail unless its IoT policy allows it. On the real system IoT Core drops the whole connection, so apply Terraform before deploying the Pi.
- **IoT rule SQL:** `e2e_test.go` knows only the SQL the rules use today, and fails on anything else. Teach it the new form.

Run Go tests with `-count=1` when only Python or Terraform changed: Go's test cache doesn't see those files. `scripts/test.sh` and CI do.

## What these don't cover

The parts that need the real thing: GPIO and the relay, the camera and its tuning, iPhone and Galaxy behaviour (Face ID, background, home-screen apps), Siri and Google Home, and whether AWS accepts the Terraform. Check those by hand after a change that touches them, with as few door moves as possible.
