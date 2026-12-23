// Command lambda is the garaged API's Lambda entry point. Built for
// linux/arm64 as "bootstrap" for the provided.al2023 runtime; see
// scripts/api-build.sh.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/iotdataplane"
	"github.com/aws/aws-sdk-go-v2/service/ssm"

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
	// Optional: the name Google Home commands show as (docs/google-home.md).
	cfg.GoogleShownAs = os.Getenv("GOOGLE_SHOWN_AS")

	live := &api.KVS{AWS: awsCfg, ChannelARN: mustEnv(log, "LIVE_CHANNEL")}
	// Runs while the first request checks its token, so a cold start doesn't
	// wait for the channel lookup when someone opens live video.
	go live.Warm(context.Background())

	if cfg.AlertFloorMin, err = strconv.Atoi(mustEnv(log, "OPEN_ALERT_FLOOR_MIN")); err != nil {
		log.Error("OPEN_ALERT_FLOOR_MIN must be a number", "err", err)
		os.Exit(1)
	}

	// The VAPID key is read from SSM on the first notification request, not
	// here, so it never slows a door command's cold start.
	vapid := &api.SSMKey{Client: ssm.NewFromConfig(awsCfg), Name: mustEnv(log, "VAPID_KEY_PARAM")}

	poolID := mustEnv(log, "USER_POOL_ID")
	h := &api.Handler{
		Cfg: cfg,
		Store: &api.Dynamo{
			Client:        dynamodb.NewFromConfig(awsCfg),
			TokensTable:   mustEnv(log, "TOKENS_TABLE"),
			AuditTable:    mustEnv(log, "AUDIT_TABLE"),
			LimitsTable:   mustEnv(log, "LIMITS_TABLE"),
			PeopleTable:   mustEnv(log, "PEOPLE_TABLE"),
			EventsTable:   mustEnv(log, "EVENTS_TABLE"),
			SettingsTable: mustEnv(log, "SETTINGS_TABLE"),
			PushTable:     mustEnv(log, "PUSH_TABLE"),
			HistoryTable:  mustEnv(log, "HISTORY_TABLE"),
		},
		Push: &api.WebPush{
			HTTP:    &http.Client{Timeout: 5 * time.Second},
			Subject: mustEnv(log, "VAPID_SUBJECT"),
			Key:     vapid.Get,
		},
		Verifier: &api.JWTVerifier{
			Issuer:   "https://cognito-idp." + awsCfg.Region + ".amazonaws.com/" + poolID,
			ClientID: mustEnv(log, "APP_CLIENT_ID"),
			HTTP:     &http.Client{Timeout: 3 * time.Second},
		},
		Directory: &api.Cognito{Client: cognitoidentityprovider.NewFromConfig(awsCfg), PoolID: poolID},
		Door: &api.IoT{
			Client: iotdataplane.NewFromConfig(awsCfg, func(o *iotdataplane.Options) {
				o.BaseEndpoint = &endpoint
			}),
			ThingName: mustEnv(log, "THING_NAME"),
		},
		Photos: api.NewS3Photos(awsCfg, mustEnv(log, "SNAPSHOT_BUCKET")),
		Live:   live,
		Log:    log,
		// Home access (lan.go) is on once the app's host name is set.
		LanRPID: os.Getenv("LAN_RP_ID"),
		Metrics: func(now time.Time, m map[string]float64) {
			fmt.Println(string(api.EMFLine(now, cfg.Door, m)))
		},
	}
	// Google Home (docs/google-home.md) is on once its Cognito client exists.
	if id := os.Getenv("GOOGLE_CLIENT_ID"); id != "" {
		h.Google = &api.JWTVerifier{
			Issuer:   "https://cognito-idp." + awsCfg.Region + ".amazonaws.com/" + poolID,
			ClientID: id,
			HTTP:     &http.Client{Timeout: 3 * time.Second},
		}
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
