# api

Two Go Lambdas: the HTTP API behind API Gateway, and the alerts that run every 5 minutes and when the Pi reports a cat. The contract is in [docs/api.md](../docs/api.md).

| Path                         | What                                                       |
| ---------------------------- | ---------------------------------------------------------- |
| `cmd/lambda/main.go`         | the API's entry point: AWS clients, environment            |
| `cmd/alerts/main.go`         | the alerts' entry point                                    |
| `cmd/vapid/main.go`          | makes the Web Push key pair, once                          |
| `internal/api/handler.go`    | routes, auth, rate limit, publish                          |
| `internal/api/auth.go`, `jwt.go` | who's asking: a Cognito sign-in or a voice key         |
| `internal/api/alerts.go`     | door left open, Pi offline; `cats.go`, `travel_check.go`   |
| `internal/api/google.go`     | Google Home's requests                                     |
| `internal/api/dynamo*.go`    | DynamoDB: people, keys, audit log, rate limit, settings    |
| `internal/api/iot.go`        | publish and shadow read through IoT Core's data plane      |
| `internal/api/*_test.go`     | tests ([docs/testing.md](../docs/testing.md))              |

```bash
go test ./...                 # no AWS needed
../scripts/api-build.sh       # build/bootstrap for linux/arm64
```
