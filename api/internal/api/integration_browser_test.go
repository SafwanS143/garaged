//go:build integration

package api

// The open-too-long alert, end to end into a real browser: the real Alerter,
// DynamoDB tables, SSM key and Web Push sender, and a real Chrome
// subscription through Google's push service. Only the door is a fake (an
// OPEN shadow), so nothing moves and nothing waits 90 minutes.
//
// It is kept away from the real door and the family's phones: it checks a
// made-up door ("it-<run>", so its own settings and alert items), and its
// store only ever lists the test subscription.
//
//	GARAGED_BROWSER_SUB=<file from the puppeteer script> \
//	  go test -tags integration -run IntegrationBrowser -v ./internal/api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

// onlyThese limits the alert's recipients to the test subscription.
type onlyThese struct {
	*Dynamo
	person string
}

func (o onlyThese) ListPushSubs(ctx context.Context, _ string) ([]PushSub, error) {
	return o.Dynamo.ListPushSubs(ctx, o.person)
}

func TestIntegrationBrowserAlert(t *testing.T) {
	raw, err := os.ReadFile(env(t, "GARAGED_BROWSER_SUB"))
	if err != nil {
		t.Fatal(err)
	}
	var sub subscribeRequest
	if err := json.Unmarshal(raw, &sub); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	awsCfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("ca-central-1"))
	if err != nil {
		t.Fatal(err)
	}
	ddb := dynamodb.NewFromConfig(awsCfg)
	dyn := &Dynamo{Client: ddb, PeopleTable: "garaged-people", SettingsTable: "garaged-settings", PushTable: "garaged-push"}
	run := NewCommandID(time.Now())[2:]
	person, door := "it-browser-"+run, "it-"+run

	if err := dyn.PutPerson(ctx, Person{Sub: person, Name: "IT browser", Role: RoleFamily, Status: StatusActive, CreatedAt: "2000-01-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	p := PushSub{Person: person, ID: SubscriptionID(sub.Endpoint), Endpoint: sub.Endpoint, P256dh: sub.Keys.P256dh, Auth: sub.Keys.Auth, Device: "Chrome", SavedAt: time.Now()}
	if err := dyn.PutPushSub(ctx, p); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = dyn.DeletePushSub(ctx, person, p.ID)
		_, _ = ddb.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String("garaged-people"), Key: map[string]av{"sub": s(person)}})
		for _, k := range []string{settingsKey(door), alertKey(door)} {
			_, _ = ddb.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String("garaged-settings"), Key: map[string]av{"k": s(k)}})
		}
	})

	now := time.Now()
	shadow := fmt.Sprintf(`{"state":{"reported":{"state":"OPEN","state_since":%f,"source":"local","reported_at":%f}}}`,
		unixSeconds(now.Add(-2*time.Hour)), unixSeconds(now.Add(-30*time.Second)))
	key := &SSMKey{Client: ssm.NewFromConfig(awsCfg), Name: "/garaged/vapid-private-key"}
	a := &Alerter{
		Door: door, StaleAfter: 11 * time.Minute, AlertFloorMin: 15,
		Store:    onlyThese{Dynamo: dyn, person: person},
		DoorLink: &fakeDoor{shadow: []byte(shadow)},
		Push:     &WebPush{HTTP: &http.Client{Timeout: 10 * time.Second}, Subject: "https://github.com/SafwanS143/garaged", Key: key.Get},
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	res, err := a.Check(ctx)
	if err != nil || res.Action != "alert" || res.Sent != 1 {
		t.Fatalf("first check: %+v %v", res, err)
	}
	t.Logf("ok  alert pushed through %s: %+v", hostOf(sub.Endpoint), res)
	res, err = a.Check(ctx)
	if err != nil || res.Action != "none" || res.Sent != 0 {
		t.Fatalf("second check must send nothing (claimed): %+v %v", res, err)
	}
	t.Logf("ok  second run sends nothing: %s", res.Why)
}
