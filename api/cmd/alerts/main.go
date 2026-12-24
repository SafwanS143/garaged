// Command alerts is the open-too-long check, the Pi's link check and the daily
// maintenance check, run by EventBridge Scheduler every 5 minutes as its own
// Lambda (garaged-alerts). The Pi's cat sightings come here too, through an
// IoT rule. Built like the API Lambda; see scripts/api-build.sh.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"
	_ "time/tzdata" // the Lambda runtime may not have the time zones

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/iotdataplane"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/ssm"

	"github.com/SafwanS143/garaged/api/internal/api"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(log)

	awsCfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		log.Error("aws config", "err", err)
		os.Exit(1)
	}
	endpoint := "https://" + mustEnv(log, "IOT_ENDPOINT")
	floor, err := strconv.Atoi(mustEnv(log, "OPEN_ALERT_FLOOR_MIN"))
	if err != nil {
		log.Error("OPEN_ALERT_FLOOR_MIN must be a number", "err", err)
		os.Exit(1)
	}

	zone, err := time.LoadLocation(mustEnv(log, "GARAGE_TZ"))
	if err != nil {
		log.Error("GARAGE_TZ must be a time zone", "err", err)
		os.Exit(1)
	}

	door := mustEnv(log, "DOOR")
	key := &api.SSMKey{Client: ssm.NewFromConfig(awsCfg), Name: mustEnv(log, "VAPID_KEY_PARAM")}
	a := &api.Alerter{
		Door:          door,
		StaleAfter:    api.DefaultConfig().StaleAfter,
		AlertFloorMin: floor,
		Store: &api.Dynamo{
			Client:        dynamodb.NewFromConfig(awsCfg),
			PeopleTable:   mustEnv(log, "PEOPLE_TABLE"),
			EventsTable:   mustEnv(log, "EVENTS_TABLE"),
			SettingsTable: mustEnv(log, "SETTINGS_TABLE"),
			PushTable:     mustEnv(log, "PUSH_TABLE"),
			HistoryTable:  mustEnv(log, "HISTORY_TABLE"),
		},
		DoorLink: &api.IoT{
			Client: iotdataplane.NewFromConfig(awsCfg, func(o *iotdataplane.Options) {
				o.BaseEndpoint = &endpoint
			}),
			ThingName: mustEnv(log, "THING_NAME"),
		},
		Push: &api.WebPush{
			HTTP:    &http.Client{Timeout: 10 * time.Second},
			Subject: mustEnv(log, "VAPID_SUBJECT"),
			Key:     key.Get,
		},
		Photos: &api.S3Saver{Client: s3.NewFromConfig(awsCfg), Bucket: mustEnv(log, "SNAPSHOT_BUCKET")},
		Zone:   zone,
		Log:    log,
		// Home access: the daily allow-list publish (optional).
		LanRPID:     os.Getenv("LAN_RP_ID"),
		TopicPrefix: mustEnv(log, "TOPIC_PREFIX"),
		// Embedded metric format: a line on stdout becomes CloudWatch metrics.
		Metrics: func(now time.Time, m map[string]float64) {
			fmt.Println(string(api.EMFLine(now, door, m)))
		},
	}

	// The daily maintenance check (docs/maintenance.md).
	lat, latErr := strconv.ParseFloat(mustEnv(log, "WEATHER_LAT"), 64)
	lon, lonErr := strconv.ParseFloat(mustEnv(log, "WEATHER_LON"), 64)
	if err := errors.Join(latErr, lonErr); err != nil {
		log.Error("WEATHER_LAT and WEATHER_LON must be numbers", "err", err)
		os.Exit(1)
	}
	a.Weather = &api.OpenMeteo{HTTP: &http.Client{Timeout: 8 * time.Second}, Lat: lat, Lon: lon}
	topic, mail := mustEnv(log, "ALARM_TOPIC"), sns.NewFromConfig(awsCfg)
	a.Email = func(ctx context.Context, subject, body string) error {
		_, err := mail.Publish(ctx, &sns.PublishInput{TopicArn: &topic, Subject: &subject, Message: &body})
		return err
	}

	lambda.Start(func(ctx context.Context, event json.RawMessage) error {
		if api.IsDetection(event) {
			res, err := a.HandleDetection(ctx, event)
			if err != nil {
				log.Error("detection failed", "err", err, "result", res)
			} else {
				log.Info("detection", "result", res)
			}
			return err
		}
		// Every check runs every time; any of them failing marks the run as an error
		// in CloudWatch (alarmed on). The next run, 5 minutes later, is the retry.
		res, err := a.Check(ctx)
		if err != nil {
			log.Error("check failed", "err", err, "result", res)
		} else {
			log.Info("check", "result", res)
		}
		link, lerr := a.CheckLink(ctx)
		if lerr != nil {
			log.Error("link check failed", "err", lerr, "result", link)
		} else {
			log.Info("link", "result", link)
		}
		_, aerr := a.RefreshACL(ctx)
		if aerr != nil {
			log.Error("allow-list refresh failed", "err", aerr)
		}
		travel, terr := a.CheckTravel(ctx)
		if terr != nil {
			log.Error("maintenance check failed", "err", terr, "result", travel)
		} else if travel.Action != "none" || travel.Why != "" {
			log.Info("maintenance", "result", travel)
		}
		return errors.Join(err, lerr, aerr, terr)
	})
}

func mustEnv(log *slog.Logger, name string) string {
	v := os.Getenv(name)
	if v == "" {
		log.Error("missing environment variable", "name", name)
		os.Exit(1)
	}
	return v
}
