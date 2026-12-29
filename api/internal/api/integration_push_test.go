//go:build integration

package api

// Push and alerts against the deployed stack, over HTTPS, as real Cognito users:
// the alert settings (family can read, only admins can change, voice keys
// can't touch them) and the push routes, through CloudFront exactly as the
// PWA calls them. A notification is sent to a made-up subscription at FCM
// and at Apple, so the real push services check our VAPID signature.
//
//	cd api && AWS_PROFILE=garaged go test -tags integration -run IntegrationPush -v ./internal/api
//
// Needs GARAGED_POOL_ID, GARAGED_CLIENT_ID, GARAGED_APP_URL and
// GARAGED_API_URL (terraform output). Nothing here moves the door. Two
// temporary users and a voice key are made and deleted again, and the
// settings item is put back exactly as it was; the audit log keeps its
// entries, marked with the actors "IT admin" and "IT family".

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	cip "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	ciptypes "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

func TestIntegrationPushAndSettings(t *testing.T) {
	poolID, clientID := env(t, "GARAGED_POOL_ID"), env(t, "GARAGED_CLIENT_ID")
	appURL, apiURL := strings.TrimRight(env(t, "GARAGED_APP_URL"), "/"), env(t, "GARAGED_API_URL")
	ctx := context.Background()
	awsCfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("ca-central-1"))
	if err != nil {
		t.Fatal(err)
	}
	ddb, cognito := dynamodb.NewFromConfig(awsCfg), cip.NewFromConfig(awsCfg)
	store := &Dynamo{Client: ddb, TokensTable: "garaged-tokens", AuditTable: "garaged-audit",
		PeopleTable: "garaged-people", SettingsTable: "garaged-settings", PushTable: "garaged-push"}
	run := NewCommandID(time.Now())[2:]

	// Put the settings back exactly as they were, whatever happens.
	before, err := ddb.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String("garaged-settings"), Key: map[string]av{"k": s("door-1")}, ConsistentRead: aws.Bool(true)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if before.Item == nil {
			_, _ = ddb.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String("garaged-settings"), Key: map[string]av{"k": s("door-1")}})
		} else {
			_, _ = ddb.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String("garaged-settings"), Item: before.Item})
		}
	})

	// Two real Cognito users, signed in through the PWA's own app client.
	signIn := func(name string, admin bool) (sub, token string) {
		t.Helper()
		email := fmt.Sprintf("success+garaged-it-%s-%s@simulator.amazonses.com", strings.ToLower(strings.Fields(name)[1]), run)
		pw := make([]byte, 18)
		_, _ = rand.Read(pw)
		password := fmt.Sprintf("%x-Aa1", pw)
		u, err := cognito.AdminCreateUser(ctx, &cip.AdminCreateUserInput{
			UserPoolId: &poolID, Username: &email, MessageAction: ciptypes.MessageActionTypeSuppress,
			UserAttributes: []ciptypes.AttributeType{{Name: aws.String("email"), Value: &email}, {Name: aws.String("email_verified"), Value: aws.String("true")}},
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range u.User.Attributes {
			if aws.ToString(a.Name) == "sub" {
				sub = aws.ToString(a.Value)
			}
		}
		t.Cleanup(func() {
			_, _ = cognito.AdminDeleteUser(ctx, &cip.AdminDeleteUserInput{UserPoolId: &poolID, Username: &email})
			_, _ = ddb.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String("garaged-people"), Key: map[string]av{"sub": s(sub)}})
		})
		if _, err := cognito.AdminSetUserPassword(ctx, &cip.AdminSetUserPasswordInput{UserPoolId: &poolID, Username: &email, Password: &password, Permanent: true}); err != nil {
			t.Fatal(err)
		}
		groups := []string{OperatorGroup}
		role := RoleFamily
		if admin {
			groups, role = append(groups, AdminGroup), RoleAdmin
		}
		for _, g := range groups {
			if _, err := cognito.AdminAddUserToGroup(ctx, &cip.AdminAddUserToGroupInput{UserPoolId: &poolID, Username: &email, GroupName: aws.String(g)}); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.PutPerson(ctx, Person{Sub: sub, Name: name, Email: email, Role: role, Status: StatusActive, CreatedAt: "2000-01-01T00:00:00Z"}); err != nil {
			t.Fatal(err)
		}
		auth, err := cognito.InitiateAuth(ctx, &cip.InitiateAuthInput{
			ClientId: &clientID, AuthFlow: ciptypes.AuthFlowTypeUserAuth,
			AuthParameters: map[string]string{"USERNAME": email, "PREFERRED_CHALLENGE": "PASSWORD", "PASSWORD": password},
		})
		if err != nil || auth.AuthenticationResult == nil {
			t.Fatalf("sign in %s: %v (challenge %v)", name, err, auth)
		}
		return sub, aws.ToString(auth.AuthenticationResult.AccessToken)
	}
	adminSub, admin := signIn("IT admin", true)
	familySub, family := signIn("IT family", false)
	t.Cleanup(func() {
		for _, who := range []string{adminSub, familySub} {
			subs, _ := store.ListPushSubs(ctx, who)
			for _, p := range subs {
				_ = store.DeletePushSub(ctx, who, p.ID)
			}
		}
	})

	call := func(method, url, token string, body any) (int, map[string]any) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, url, rd)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("User-Agent", "garaged integration test (Windows)")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	expect := func(step string, got, want int, body map[string]any) {
		t.Helper()
		if got != want {
			t.Fatalf("%s: got %d %v, want %d", step, got, body, want)
		}
		t.Logf("ok  %-52s %d", step, got)
	}
	door := appURL + "/doors/1"

	// -- settings --
	st, b := call("GET", door+"/settings", family, nil)
	expect("family reads the settings", st, 200, b)
	alertBefore, remindBefore := b["open_alert_min"], b["open_reminder_min"]
	st, b = call("PUT", door+"/settings", family, map[string]int{"open_alert_min": 30})
	expect("family PUT /settings is refused", st, 403, b)
	st, b = call("PUT", door+"/settings", admin, map[string]int{"open_alert_min": 14})
	expect("admin: 14 min is out of range", st, 400, b)
	st, b = call("PUT", door+"/settings", admin, map[string]int{"open_reminder_min": 10})
	expect("admin: a 10 min reminder is out of range", st, 400, b)
	st, b = call("PUT", door+"/settings", admin, map[string]int{"open_alert_min": 45, "open_reminder_min": 30})
	expect("admin changes both", st, 200, b)
	if b["open_alert_min"] != float64(45) || b["open_reminder_min"] != float64(30) || b["updated_by"] != "IT admin" {
		t.Fatalf("after PUT: %v", b)
	}
	st, b = call("GET", door+"/settings", family, nil)
	expect("family sees the change", st, 200, b)
	if b["open_alert_min"] != float64(45) {
		t.Fatalf("family read %v", b)
	}
	audit := findAdminAudit(t, ddb, "IT admin")
	want := fmt.Sprintf("open_alert_min %v -> 45; open_reminder_min %v -> 30", alertBefore, remindBefore)
	if audit != want {
		t.Fatalf("audit detail %q, want %q", audit, want)
	}
	t.Logf("ok  %-52s %q", "audit log has who, old and new", audit)

	// A voice key, straight at API Gateway (the path Siri takes): no settings.
	st, b = call("POST", appURL+"/admin/keys", admin, map[string]string{"name": "IT push key"})
	expect("admin makes a voice key", st, 201, b)
	secret := b["secret"].(string)
	t.Cleanup(func() {
		_, _ = ddb.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String("garaged-tokens"), Key: map[string]av{"hash": s(HashToken(secret))}})
	})
	st, b = call("PUT", apiURL+"/settings", secret, map[string]int{"open_alert_min": 30})
	expect("voice key PUT /settings is refused", st, 403, b)
	st, b = call("GET", apiURL+"/settings", secret, nil)
	expect("voice key GET /settings is refused", st, 403, b)
	st, b = call("GET", appURL+"/push/key", secret, nil)
	expect("voice key can't use /push", st, 403, b)

	// -- push --
	st, b = call("GET", appURL+"/push/key", family, nil)
	expect("public key (Lambda reads SSM)", st, 200, b)
	param, err := ssm.NewFromConfig(awsCfg).GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String("/garaged/vapid-private-key"), WithDecryption: aws.Bool(true)})
	if err != nil {
		t.Fatal(err)
	}
	key, err := ParseVAPIDKey(aws.ToString(param.Parameter.Value))
	if err != nil || b["public_key"] != key.PublicKey() {
		t.Fatalf("public key %v doesn't match the SSM key (%v)", b["public_key"], err)
	}

	st, b = call("POST", appURL+"/push/subscriptions", family, map[string]any{"endpoint": "https://example.com/push", "keys": map[string]string{}})
	expect("an endpoint that isn't a push service is refused", st, 400, b)
	for _, ep := range []string{
		"https://fcm.googleapis.com/fcm/send/garaged-it-" + run + ":APA91bNotARealToken",
		"https://web.push.apple.com/QGarage-it-" + run,
	} {
		br := newBrowser(t).sub(ep)
		st, b = call("POST", appURL+"/push/subscriptions", family, map[string]any{"endpoint": br.Endpoint, "keys": map[string]string{"p256dh": br.P256dh, "auth": br.Auth}})
		expect("subscribe "+hostOf(ep), st, 201, b)
		if b["id"] != SubscriptionID(ep) || b["device"] != "Windows" {
			t.Fatalf("subscribe: %v", b)
		}
	}
	// The push services don't know these made-up phones: FCM answers 410
	// (gone, so it's deleted), Apple 400 BadDeviceToken (our token isn't even
	// in Apple's format; kept, as only 404/410 mean gone). What matters is
	// that neither refuses our VAPID signature: that would be 401 or 403.
	st, b = call("POST", appURL+"/push/test", family, nil)
	expect("test push to the made-up phones", st, 200, b)
	t.Logf("    push services answered: %v", b)
	if b["sent"].(float64)+b["removed"].(float64)+b["failed"].(float64) != 2 || b["removed"].(float64) < 1 {
		t.Fatalf("want the FCM one removed (410): %v (see the Lambda log)", b)
	}
	subs, _ := store.ListPushSubs(ctx, familySub)
	for _, p := range subs {
		if strings.Contains(p.Endpoint, "fcm.googleapis.com") {
			t.Fatal("the 410 subscription was kept")
		}
	}
	t.Logf("ok  %-52s", "the gone (410) subscription was deleted")
	sender := &WebPush{HTTP: http.DefaultClient, Subject: "https://github.com/SafwanS143/garaged",
		Key: func(context.Context) (*VAPIDKey, error) { return key, nil }}
	for _, ep := range []string{"https://fcm.googleapis.com/fcm/send/garaged-it-" + run, "https://web.push.apple.com/QGarage-it-" + run} {
		err := sender.Send(ctx, newBrowser(t).sub(ep), []byte(`{"title":"test"}`), PushOptions{TTL: time.Minute})
		var pe *PushError
		if !errors.As(err, &pe) || pe.Status == 401 || pe.Status == 403 {
			t.Fatalf("%s: %v (a 401/403 means the VAPID signature was refused)", hostOf(ep), err)
		}
		t.Logf("ok  %-52s %d %s", hostOf(ep)+" accepts the VAPID signature", pe.Status, pe.Body)
	}

	br := newBrowser(t).sub("https://fcm.googleapis.com/fcm/send/garaged-it-delete-" + run)
	call("POST", appURL+"/push/subscriptions", admin, map[string]any{"endpoint": br.Endpoint, "keys": map[string]string{"p256dh": br.P256dh, "auth": br.Auth}})
	st, b = call("DELETE", appURL+"/push/subscriptions/"+SubscriptionID(br.Endpoint), family, nil)
	expect("someone else's id: nothing to delete", st, 200, b)
	if subs, _ := store.ListPushSubs(ctx, adminSub); len(subs) != 1 {
		t.Fatal("family member removed the admin's subscription")
	}
	st, b = call("DELETE", appURL+"/push/subscriptions/"+SubscriptionID(br.Endpoint), admin, nil)
	expect("unsubscribe your own", st, 200, b)
	if subs, _ := store.ListPushSubs(ctx, adminSub); len(subs) != 0 {
		t.Fatal("still subscribed")
	}
}

// findAdminAudit returns the newest settings.update detail by actor.
func findAdminAudit(t *testing.T, ddb *dynamodb.Client, actor string) string {
	t.Helper()
	var detail string
	var newest float64
	var start map[string]av
	for {
		out, err := ddb.Scan(context.Background(), &dynamodb.ScanInput{
			TableName:                 aws.String("garaged-audit"),
			FilterExpression:          aws.String("kind = :k AND actor = :a AND #ac = :act"),
			ExpressionAttributeNames:  map[string]string{"#ac": "action"},
			ExpressionAttributeValues: map[string]av{":k": s("admin"), ":a": s(actor), ":act": s("settings.update")},
			ExclusiveStartKey:         start,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range out.Items {
			if at := num(it, "at"); at > newest {
				newest, detail = at, str(it, "detail")
			}
		}
		if len(out.LastEvaluatedKey) == 0 {
			return detail
		}
		start = out.LastEvaluatedKey
	}
}
