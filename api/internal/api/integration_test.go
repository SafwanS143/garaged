//go:build integration

package api

// Every Settings flow against the real AWS resources: DynamoDB tables,
// Cognito and IoT Core, through the same Handler the Lambda runs, and then
// over HTTP against the deployed API. Unit tests use a fake store, which is
// how a DynamoDB rejection ("allow" sent an unused value) went unnoticed.
//
//	cd api && AWS_PROFILE=garaged go test -tags integration -run Integration -v ./internal/api
//
// Needs (from `terraform output` in infra/main): GARAGED_POOL_ID,
// GARAGED_IOT_ENDPOINT and GARAGED_API_URL. Nothing here moves the door: the
// only door call is GET /status. Everything it creates (a temporary admin, a
// voice key, an invited person at the SES mailbox simulator) is deleted at
// the end; the audit log keeps its entries, marked with the actor "IT test".

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	cip "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/iotdataplane"
)

// itVerifier stands in for Cognito sign-in: "it:<sub>" is that person, and
// subs starting "it-admin" are in garage-admins. Everything after sign-in is real.
type itVerifier struct{}

func (itVerifier) Verify(_ context.Context, raw string) (*Claims, error) {
	sub, ok := strings.CutPrefix(raw, "it:")
	if !ok {
		return nil, ErrBadJWT
	}
	c := &Claims{Sub: sub, Groups: []string{OperatorGroup}}
	if strings.HasPrefix(sub, "it-admin") {
		c.Groups = append(c.Groups, AdminGroup)
	}
	return c, nil
}

func env(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Skipf("set %s (terraform output) to run the integration test", name)
	}
	return v
}

func TestIntegrationSettingsFlows(t *testing.T) {
	poolID, iotEndpoint, apiURL := env(t, "GARAGED_POOL_ID"), env(t, "GARAGED_IOT_ENDPOINT"), env(t, "GARAGED_API_URL")
	ctx := context.Background()
	awsCfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("ca-central-1"))
	if err != nil {
		t.Fatal(err)
	}
	ddb := dynamodb.NewFromConfig(awsCfg)
	cognito := cip.NewFromConfig(awsCfg)
	store := &Dynamo{Client: ddb, TokensTable: "garaged-tokens", AuditTable: "garaged-audit",
		LimitsTable: "garaged-limits", PeopleTable: "garaged-people", EventsTable: "garaged-events"}
	endpoint := "https://" + iotEndpoint
	h := &Handler{
		Cfg:       DefaultConfig(),
		Store:     store,
		Door:      &IoT{Client: iotdataplane.NewFromConfig(awsCfg, func(o *iotdataplane.Options) { o.BaseEndpoint = &endpoint }), ThingName: "garage-door-1"},
		Photos:    NewS3Photos(awsCfg, "unused"),
		Verifier:  itVerifier{},
		Directory: &Cognito{Client: cognito, PoolID: poolID},
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	admin := "it-admin-" + NewCommandID(time.Now())[2:]
	as := "it:" + admin
	if err := store.PutPerson(ctx, Person{Sub: admin, Name: "IT test", Role: RoleAdmin, Status: StatusActive, CreatedAt: "2000-01-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	var keyHash, invitedSub string
	const invitedEmail = "success@simulator.amazonses.com" // SES's test mailbox: accepts and discards
	t.Cleanup(func() {
		_, _ = ddb.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String("garaged-people"), Key: map[string]av{"sub": s(admin)}})
		if keyHash != "" {
			_, _ = ddb.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String("garaged-tokens"), Key: map[string]av{"hash": s(keyHash)}})
		}
		if invitedSub != "" {
			_, _ = ddb.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String("garaged-people"), Key: map[string]av{"sub": s(invitedSub)}})
		}
		_, _ = cognito.AdminDeleteUser(ctx, &cip.AdminDeleteUserInput{UserPoolId: &poolID, Username: aws.String(invitedEmail)})
	})

	do := func(method, path, token, body string, id, action string) (int, map[string]any) {
		t.Helper()
		req := request(method, path, token, body)
		if id != "" {
			req = withPath(req, id, action)
		}
		status, b, _ := call(t, h, req)
		return status, b
	}
	expect := func(step string, got, want int, body map[string]any) {
		t.Helper()
		if got != want {
			t.Fatalf("%s: got %d %v, want %d", step, got, body, want)
		}
		t.Logf("ok  %-44s %d", step, got)
	}
	// The deployed API, over HTTP, with a voice key: the path Siri takes.
	viaHTTP := func(step, secret string, want int) {
		t.Helper()
		req, _ := http.NewRequest("GET", apiURL+"/status", nil)
		req.Header.Set("Authorization", "Bearer "+secret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s: deployed API got %d %s, want %d", step, resp.StatusCode, b, want)
		}
		t.Logf("ok  %-44s %d (deployed API)", step, resp.StatusCode)
	}

	st, b := do("GET", "/me", as, "", "", "")
	expect("me as admin", st, 200, b)

	// -- voice keys --
	st, b = do("POST", "/admin/keys", as, `{"name":"IT test key","scope":"close-only"}`, "", "")
	expect("create key", st, 201, b)
	secret, id := b["secret"].(string), b["id"].(string)
	keyHash = HashToken(secret)
	st, b = do("GET", "/admin/keys", as, "", "", "")
	expect("list keys", st, 200, b)
	if strings.Contains(mustJSON(b), secret) || strings.Contains(mustJSON(b), keyHash) {
		t.Fatal("key list leaks the secret or its hash")
	}
	viaHTTP("new key reads status", secret, 200)
	st, b = do("POST", "/admin/keys/{id}/{action}", as, "", id, "restrict")
	expect("restrict key", st, 200, b)
	viaHTTP("restricted key is refused", secret, 403)
	st, b = do("POST", "/admin/keys/{id}/{action}", as, "", id, "allow")
	expect("allow key (the bug)", st, 200, b)
	viaHTTP("allowed key works again", secret, 200)
	st, b = do("POST", "/admin/keys/{id}/{action}", as, "", id, "revoke")
	expect("revoke key", st, 200, b)
	viaHTTP("revoked key is refused", secret, 401)
	st, b = do("POST", "/admin/keys/{id}/{action}", as, "", id, "allow")
	expect("revoked key can't be allowed", st, 404, b)

	// -- people --
	st, b = do("POST", "/admin/people", as, `{"name":"IT invitee","email":"`+invitedEmail+`"}`, "", "")
	expect("invite person (Cognito emails them)", st, 201, b)
	invitedSub = b["id"].(string)
	st, b = do("POST", "/admin/people", as, `{"name":"IT invitee","email":"`+invitedEmail+`"}`, "", "")
	expect("invite the same email again", st, 409, b)
	st, b = do("GET", "/admin/people", as, "", "", "")
	expect("list people", st, 200, b)
	if !strings.Contains(mustJSON(b), invitedSub) {
		t.Fatal("invited person not listed")
	}
	them := "it:" + invitedSub
	st, b = do("GET", "/doors/{door}/status", them, "", "", "")
	expect("family member reads status", st, 200, b)
	st, b = do("GET", "/admin/keys", them, "", "", "")
	expect("family member can't use admin", st, 403, b)
	st, b = do("POST", "/admin/people/{id}/{action}", as, "", invitedSub, "restrict")
	expect("restrict person", st, 200, b)
	st, b = do("GET", "/doors/{door}/status", them, "", "", "")
	expect("restricted person is refused", st, 403, b)
	st, b = do("POST", "/admin/people/{id}/{action}", as, "", invitedSub, "allow")
	expect("allow person", st, 200, b)
	st, b = do("GET", "/doors/{door}/status", them, "", "", "")
	expect("allowed person works again", st, 200, b)
	st, b = do("POST", "/admin/people/{id}/{action}", as, "", admin, "restrict")
	expect("can't restrict yourself", st, 400, b)
	st, b = do("POST", "/admin/people/{id}/{action}", as, "", invitedSub, "remove")
	expect("remove person", st, 200, b)
	u, err := cognito.AdminGetUser(ctx, &cip.AdminGetUserInput{UserPoolId: &poolID, Username: aws.String(invitedEmail)})
	if err != nil || u.Enabled {
		t.Fatalf("removed person still enabled in Cognito (err %v)", err)
	}
	t.Logf("ok  %-44s disabled", "removed person in Cognito")
	st, b = do("GET", "/doors/{door}/status", them, "", "", "")
	expect("removed person is refused", st, 401, b)
	st, b = do("POST", "/admin/people/{id}/{action}", as, "", invitedSub, "allow")
	expect("removed person can't be allowed", st, 404, b)

	// -- activity --
	st, b = do("GET", "/doors/{door}/events", as, "", "", "")
	expect("activity log", st, 200, b)
}
