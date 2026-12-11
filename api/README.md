# api

The Go Lambda behind API Gateway: `POST /doors/1/commands`, `GET /doors/1/status`, `GET /doors/1/commands/{id}`. The contract is in [docs/api.md](../docs/api.md).

| Path                         | What                                                       |
| ---------------------------- | ---------------------------------------------------------- |
| `cmd/lambda/main.go`         | entry point: AWS clients, environment, `lambda.Start`      |
| `internal/api/handler.go`    | routes, auth, rate limit, publish                          |
| `internal/api/dynamo.go`     | tokens, audit log and rate-limit transaction in DynamoDB   |
| `internal/api/iot.go`        | publish and shadow read through IoT Core's data plane      |
| `internal/api/*_test.go`     | handler tests against a fake store and fake IoT            |

```bash
go test ./...                 # no AWS needed
../scripts/api-build.sh       # build/bootstrap for linux/arm64
```
