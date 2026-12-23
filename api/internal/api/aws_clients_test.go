package api

// The small AWS adapters (Cognito, IoT Core, SSM) against a stub that speaks
// their HTTP protocols: what they send, and how they read an error.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	cip "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	"github.com/aws/aws-sdk-go-v2/service/iotdataplane"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

type awsCall struct {
	op   string // "AdminCreateUser", or "POST /topics/x?qos=1"
	body map[string]any
	raw  string
}

// awsStub answers each operation from `answers`: a JSON document, or "!Name"
// for an error of that type. Anything else gets {}.
func awsStub(t *testing.T, answers map[string]string) (aws.Config, *[]awsCall) {
	t.Helper()
	calls := &[]awsCall{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		c := awsCall{op: r.Method + " " + r.URL.RequestURI(), raw: string(raw)}
		if target := r.Header.Get("X-Amz-Target"); target != "" {
			c.op = target[strings.LastIndex(target, ".")+1:]
			_ = json.Unmarshal(raw, &c.body)
		}
		*calls = append(*calls, c)
		answer := answers[c.op]
		if name, ok := strings.CutPrefix(answer, "!"); ok {
			w.Header().Set("X-Amzn-ErrorType", name)
			w.WriteHeader(400)
			answer = `{"__type":"` + name + `","message":"no"}`
		}
		_, _ = io.WriteString(w, cmpOr(answer, "{}"))
	}))
	t.Cleanup(srv.Close)
	return aws.Config{
		Region: "ca-central-1", BaseEndpoint: &srv.URL, RetryMaxAttempts: 1,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
	}, calls
}

func cmpOr(a, b string) string {
	if a == "" {
		return b
	}
	return a
}

func ops(calls []awsCall) []string {
	out := make([]string, len(calls))
	for i, c := range calls {
		out[i] = c.op
	}
	return out
}

const newUser = `{"User":{"Username":"u-1","Attributes":[{"Name":"email","Value":"mom@example.com"},{"Name":"sub","Value":"sub-1"}]}}`

func TestCognitoInvite(t *testing.T) {
	cfg, calls := awsStub(t, map[string]string{"AdminCreateUser": newUser})
	c := &Cognito{Client: cip.NewFromConfig(cfg), PoolID: "pool"}
	sub, err := c.Invite(t.Context(), "mom@example.com", "Mom", RoleAdmin)
	if err != nil || sub != "sub-1" {
		t.Fatalf("got %q, %v", sub, err)
	}
	same(t, "calls", ops(*calls), []string{"AdminCreateUser", "AdminAddUserToGroup", "AdminAddUserToGroup"})
	if g := []any{(*calls)[1].body["GroupName"], (*calls)[2].body["GroupName"]}; g[0] != OperatorGroup || g[1] != AdminGroup {
		t.Errorf("groups %v", g)
	}

	cfg, _ = awsStub(t, map[string]string{"AdminCreateUser": "!UsernameExistsException"})
	c.Client = cip.NewFromConfig(cfg)
	if _, err := c.Invite(t.Context(), "mom@example.com", "Mom", RoleFamily); !errors.Is(err, ErrExists) {
		t.Errorf("taken email: %v", err)
	}
}

func TestCognitoReplace(t *testing.T) {
	for answer, wantErr := range map[string]bool{"": false, "!UserNotFoundException": false, "!NotAuthorizedException": true} {
		cfg, calls := awsStub(t, map[string]string{"AdminDeleteUser": answer, "AdminCreateUser": newUser})
		c := &Cognito{Client: cip.NewFromConfig(cfg), PoolID: "pool"}
		sub, err := c.Replace(t.Context(), "mom@example.com", "Mom", RoleFamily)
		if (err != nil) != wantErr || (err == nil && sub != "sub-1") {
			t.Errorf("%q: got %q, %v", answer, sub, err)
		}
		if made := slices.Contains(ops(*calls), "AdminCreateUser"); made == wantErr {
			t.Errorf("%q: calls %v", answer, ops(*calls))
		}
	}
}

func TestCognitoDisableSignsOutFirst(t *testing.T) {
	cfg, calls := awsStub(t, map[string]string{"ListUsers": `{"Users":[{"Username":"u-1"}]}`})
	c := &Cognito{Client: cip.NewFromConfig(cfg), PoolID: "pool"}
	if err := c.Disable(t.Context(), "sub-1"); err != nil {
		t.Fatal(err)
	}
	same(t, "calls", ops(*calls), []string{"ListUsers", "AdminUserGlobalSignOut", "AdminDisableUser"})
	if (*calls)[0].body["Filter"] != `sub = "sub-1"` || (*calls)[2].body["Username"] != "u-1" {
		t.Errorf("calls %+v", *calls)
	}
	cfg, _ = awsStub(t, map[string]string{"ListUsers": `{"Users":[]}`})
	c.Client = cip.NewFromConfig(cfg)
	if err := c.Disable(t.Context(), "sub-x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}
}

func TestIoTPublishesAndReadsTheShadow(t *testing.T) {
	shadow := `{"state":{"reported":{"state":"CLOSED"}}}`
	cfg, calls := awsStub(t, map[string]string{"GET /things/garage-door-1/shadow": shadow})
	i := &IoT{Client: iotdataplane.NewFromConfig(cfg), ThingName: "garage-door-1"}
	must(t, i.Publish(t.Context(), "garage/door-1/commands", []byte(`{"id":"c-1"}`)))
	must(t, i.PublishRetained(t.Context(), "garage/door-1/config", []byte(`{"v":1}`)))
	b, err := i.Shadow(t.Context())
	if err != nil || string(b) != shadow {
		t.Errorf("shadow %q, %v", b, err)
	}
	// A command must never be retained: IoT Core would hand it to the Pi
	// again on every reconnect.
	if c := (*calls)[0]; strings.Contains(c.op, "retain") || !strings.Contains(c.op, "qos=1") || c.raw != `{"id":"c-1"}` {
		t.Errorf("command %+v", c)
	}
	if c := (*calls)[1]; !strings.Contains(c.op, "retain=true") {
		t.Errorf("allow-list %+v", c)
	}
	cfg, _ = awsStub(t, map[string]string{"GET /things/garage-door-1/shadow": "!ResourceNotFoundException"})
	i.Client = iotdataplane.NewFromConfig(cfg)
	if _, err := i.Shadow(t.Context()); !errors.Is(err, ErrNoShadow) {
		t.Errorf("no shadow: %v", err)
	}
}

func TestSSMKeyIsReadOnce(t *testing.T) {
	_, pem, err := NewVAPIDKey()
	must(t, err)
	doc, _ := json.Marshal(map[string]any{"Parameter": map[string]any{"Value": pem}})
	cfg, calls := awsStub(t, map[string]string{"GetParameter": string(doc)})
	k := &SSMKey{Client: ssm.NewFromConfig(cfg), Name: "/garaged/vapid-private-key"}
	for range 2 {
		if key, err := k.Get(t.Context()); err != nil || key == nil {
			t.Fatalf("got %v, %v", key, err)
		}
	}
	if len(*calls) != 1 || (*calls)[0].body["WithDecryption"] != true {
		t.Errorf("calls %+v", *calls)
	}
}
