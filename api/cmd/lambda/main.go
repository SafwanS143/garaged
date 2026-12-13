// Command lambda is the garaged API's Lambda entry point. Built for
// linux/arm64 as "bootstrap" for the provided.al2023 runtime; see
// scripts/api-build.sh.
package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/iotdataplane"

	"github.com/SafwanS143/garaged/api/internal/api"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(log)

	// Clients are made once per container and reused, so warm requests skip
	// the TLS handshakes.
	awsCfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		log.Error("aws config", "err", err)
		os.Exit(1)
	}
	endpoint := "https://" + mustEnv(log, "IOT_ENDPOINT")

	cfg := api.DefaultConfig()
	cfg.Door = mustEnv(log, "DOOR")
	cfg.TopicPrefix = mustEnv(log, "TOPIC_PREFIX")

	h := &api.Handler{
		Cfg: cfg,
		Store: &api.Dynamo{
			Client:      dynamodb.NewFromConfig(awsCfg),
			TokensTable: mustEnv(log, "TOKENS_TABLE"),
			AuditTable:  mustEnv(log, "AUDIT_TABLE"),
			LimitsTable: mustEnv(log, "LIMITS_TABLE"),
		},
		Door: &api.IoT{
			Client: iotdataplane.NewFromConfig(awsCfg, func(o *iotdataplane.Options) {
				o.BaseEndpoint = &endpoint
			}),
			ThingName: mustEnv(log, "THING_NAME"),
		},
		Photos: api.NewS3Photos(awsCfg, mustEnv(log, "SNAPSHOT_BUCKET")),
		Log:    log,
	}
	lambda.Start(h.Handle)
}

func mustEnv(log *slog.Logger, name string) string {
	v := os.Getenv(name)
	if v == "" {
		log.Error("missing environment variable", "name", name)
		os.Exit(1)
	}
	return v
}
