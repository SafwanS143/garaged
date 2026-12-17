package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

// googleVerifier accepts "goog:<sub>", the way the Google client's verifier
// only accepts that client's tokens. The app's fakeVerifier refuses them.
type googleVerifier struct{}

func (googleVerifier) Verify(_ context.Context, raw string) (*Claims, error) {
	if sub, ok := strings.CutPrefix(raw, "goog:"); ok {
		return &Claims{Sub: sub}, nil
	}
	return nil, ErrBadJWT
}

func googleHandler(t *testing.T) (*Handler, *fakeStore, *fakeDoor) {
	t.Helper()
	h, store, door, _ := peopleHandler()
	h.Google = googleVerifier{}
	door.shadow = doorShadow("CLOSED", t0.Add(-time.Minute))
	return h, store, door
}

func doorShadow(state string, reportedAt time.Time) []byte {
	return []byte(`{"state":{"reported":{"state":"` + state + `","state_since":` + jsonNum(reportedAt.Add(-time.Hour)) +
		`,"source":"local","reported_at":` + jsonNum(reportedAt) + `}}}`)
}

func googleCall(t *testing.T, h *Handler, token, body string) (int, map[string]any) {
	t.Helper()
	req := request("POST", "/google/fulfillment", token, body)
	req.PathParameters = nil
	status, out, _ := call(t, h, req)
	return status, out
}

func execBody(openPercent int, pin string) string {
	challenge := ""
	if pin != "" {
		challenge = `,"challenge":{"pin":"` + pin + `"}`
	}
	return `{"requestId":"r1","inputs":[{"intent":"action.devices.EXECUTE","payload":{"commands":[{"devices":[{"id":"door-1"}],` +
		`"execution":[{"command":"action.devices.commands.OpenClose","params":{"openPercent":` + jsonInt(openPercent) + `}` + challenge + `}]}]}}]}`
}

func jsonInt(v int) string { b, _ := json.Marshal(v); return string(b) }

// firstResult is payload.commands[0] of an EXECUTE response.
func firstResult(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	cmds, _ := body["payload"].(map[string]any)["commands"].([]any)
	if len(cmds) == 0 {
		t.Fatalf("no commands in %v", body)
	}
	return cmds[0].(map[string]any)
}

func challengeType(r map[string]any) string {
	if c, ok := r["challengeNeeded"].(map[string]any); ok {
		return c["type"].(string)
	}
	return ""
}

func setPIN(t *testing.T, store *fakeStore, sub, pin string) {
	t.Helper()
	enc, err := HashPIN(pin)
	if err != nil {
		t.Fatal(err)
	}
	store.people[sub].GooglePIN = enc
}

// -- tokens: each client's tokens work only on its own routes ------------------------------

func TestGoogleOffIs404(t *testing.T) {
	h, _, _ := googleHandler(t)
	h.Google = nil
	if status, _ := googleCall(t, h, "goog:sub-mom", execBody(0, "")); status != 404 {
		t.Fatalf("status %d, want 404 with Google Home off", status)
	}
}

func TestTokensStayOnTheirOwnRoutes(t *testing.T) {
	h, _, door := googleHandler(t)
	for name, tok := range map[string]string{"app token": "jwt:sub-mom", "voice key": goodToken, "none": ""} {
		if status, _ := googleCall(t, h, tok, execBody(0, "")); status != 401 {
			t.Errorf("%s on the Google route: status %d, want 401", name, status)
		}
	}
	// And Google's token can't drive the app's routes.
	status, _, _ := call(t, h, postCommand("goog:sub-mom", `{"intent":"close"}`))
	if status != 401 || len(door.sent) != 0 {
		t.Fatalf("Google token on /commands: status %d, sent %d; want 401 and nothing sent", status, len(door.sent))
	}
}

func TestGoogleRemovedOrUnknownPersonIs401(t *testing.T) {
	h, store, _ := googleHandler(t)
	store.people["sub-mom"].Status = StatusRemoved
	for _, tok := range []string{"goog:sub-mom", "goog:sub-nobody"} {
		if status, _ := googleCall(t, h, tok, `{"requestId":"r","inputs":[{"intent":"action.devices.SYNC"}]}`); status != 401 {
			t.Errorf("%s: status %d, want 401 (Google refreshes, fails, unlinks)", tok, status)
		}
	}
}

// -- SYNC and QUERY ----------------------------------------------------------------------

func TestGoogleSync(t *testing.T) {
	h, _, _ := googleHandler(t)
	status, body := googleCall(t, h, "goog:sub-mom", `{"requestId":"r9","inputs":[{"intent":"action.devices.SYNC"}]}`)
	if status != 200 || body["requestId"] != "r9" {
		t.Fatalf("status %d body %v", status, body)
	}
	p := body["payload"].(map[string]any)
	dev := p["devices"].([]any)[0].(map[string]any)
	if p["agentUserId"] != "sub-mom" || dev["id"] != "door-1" || dev["type"] != "action.devices.types.GARAGE" ||
		dev["attributes"].(map[string]any)["discreteOnlyOpenClose"] != true {
		t.Fatalf("payload %v", p)
	}
}

func TestGoogleQuery(t *testing.T) {
	cases := []struct {
		name, state string
		age         time.Duration
		restrict    bool
		want        map[string]any
	}{
		{"closed", "CLOSED", time.Minute, false, map[string]any{"status": "SUCCESS", "openPercent": 0.0, "online": true}},
		{"open", "OPEN", time.Minute, false, map[string]any{"status": "SUCCESS", "openPercent": 100.0}},
		{"closing", "CLOSING", time.Minute, false, map[string]any{"openPercent": 50.0, "targetOpenPercent": 0.0}},
		{"partial", "PARTIAL", time.Minute, false, map[string]any{"openPercent": 50.0}},
		{"fault", "FAULT", time.Minute, false, map[string]any{"status": "ERROR", "errorCode": "hardError"}},
		{"stale", "CLOSED", 12 * time.Minute, false, map[string]any{"status": "OFFLINE", "online": false}},
		{"restricted", "CLOSED", time.Minute, true, map[string]any{"status": "ERROR", "errorCode": "securityRestriction"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, store, door := googleHandler(t)
			door.shadow = doorShadow(tc.state, t0.Add(-tc.age))
			if tc.restrict {
				store.people["sub-mom"].Status = StatusRestricted
			}
			_, body := googleCall(t, h, "goog:sub-mom",
				`{"requestId":"q","inputs":[{"intent":"action.devices.QUERY","payload":{"devices":[{"id":"door-1"},{"id":"x"}]}}]}`)
			devs := body["payload"].(map[string]any)["devices"].(map[string]any)
			got := devs["door-1"].(map[string]any)
			for k, v := range tc.want {
				if got[k] != v {
					t.Errorf("%s = %v, want %v (all: %v)", k, got[k], v, got)
				}
			}
			if devs["x"].(map[string]any)["errorCode"] != "deviceNotFound" {
				t.Errorf("unknown device: %v", devs["x"])
			}
		})
	}
}

// -- EXECUTE -----------------------------------------------------------------------------

func TestGoogleCloseNeedsNoPINAndIsSourcedToThePerson(t *testing.T) {
	h, store, door := googleHandler(t)
	store.acks["c-test-1"] = &Ack{OK: true, Code: "pressed", State: "CLOSING"}
	store.people["sub-mom"].Status = StatusActive
	door.shadow = doorShadow("OPEN", t0.Add(-time.Minute))

	_, body := googleCall(t, h, "goog:sub-mom", execBody(0, ""))
	r := firstResult(t, body)
	if r["status"] != "PENDING" || r["states"].(map[string]any)["targetOpenPercent"] != 0.0 {
		t.Fatalf("result %v", r)
	}
	if len(door.sent) != 1 {
		t.Fatalf("sent %d commands, want 1", len(door.sent))
	}
	var msg commandMessage
	_ = json.Unmarshal(door.sent[0].payload, &msg)
	if msg.Intent != "close" || msg.Source != "google (Mom)" || !piSourceRule.MatchString(msg.Source) {
		t.Fatalf("message %+v", msg)
	}
	if rec := store.audit["c-test-1"]; rec == nil || rec.Actor != "Mom" || rec.Outcome != OutcomeSent {
		t.Fatalf("audit %+v", rec)
	}
	if len(store.limits) != 1 {
		t.Fatal("Google commands must take a rate-limit slot")
	}
}

func TestGoogleShownAs(t *testing.T) {
	h, store, door := googleHandler(t)
	h.Cfg.GoogleShownAs = "Abbo"
	door.shadow = doorShadow("OPEN", t0.Add(-time.Minute))
	googleCall(t, h, "goog:sub-me", execBody(0, ""))
	var msg commandMessage
	_ = json.Unmarshal(door.sent[0].payload, &msg)
	rec := store.audit["c-test-1"]
	if msg.Source != "google (Abbo)" || rec.Source != "google (Abbo)" || rec.Actor != "Safwan" {
		t.Fatalf("source %q, audit source %q actor %q: shown as Abbo, audited as the linked account", msg.Source, rec.Source, rec.Actor)
	}
}

func TestGoogleAckAnswers(t *testing.T) {
	cases := []struct {
		intent string
		ack    *Ack
		status string
		code   string
	}{
		{"close", nil, "PENDING", ""},
		{"open", &Ack{Code: "pressed", State: "OPENING"}, "PENDING", ""},
		{"close", &Ack{Code: "noop", State: "CLOSED"}, "ERROR", "alreadyClosed"},
		{"open", &Ack{Code: "noop", State: "OPEN"}, "ERROR", "alreadyOpen"},
		{"close", &Ack{Code: "refused", State: "OPENING"}, "ERROR", "deviceBusy"},
		{"close", &Ack{Code: "refused", State: "PARTIAL"}, "ERROR", "actionNotAvailable"},
		{"close", &Ack{Code: "refused", State: "FAULT"}, "ERROR", "hardError"},
		{"close", &Ack{Code: "refused", State: "OPEN"}, "ERROR", "deviceBusy"}, // cooldown on the Pi
		{"close", &Ack{Code: "expired"}, "ERROR", "transientError"},
	}
	for _, tc := range cases {
		r := googleAckResult(tc.intent, tc.ack)
		if r.Status != tc.status || r.ErrorCode != tc.code {
			t.Errorf("%s %+v: got %s/%s, want %s/%s", tc.intent, tc.ack, r.Status, r.ErrorCode, tc.status, tc.code)
		}
	}
}

func TestGoogleRefusalsSendNothing(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		setup  func(*fakeStore, *fakeDoor)
		status string
		code   string
	}{
		{"half open", execBody(50, ""), nil, "ERROR", "discreteOnlyOpenClose"},
		{"other command", strings.Replace(execBody(0, ""), "commands.OpenClose", "commands.OnOff", 1), nil, "ERROR", "functionNotSupported"},
		{"restricted", execBody(0, ""), func(s *fakeStore, _ *fakeDoor) { s.people["sub-mom"].Status = StatusRestricted }, "ERROR", "securityRestriction"},
		{"offline", execBody(0, ""), func(_ *fakeStore, d *fakeDoor) { d.shadow = doorShadow("OPEN", t0.Add(-20*time.Minute)) }, "OFFLINE", "deviceOffline"},
		{"never reported", execBody(0, ""), func(_ *fakeStore, d *fakeDoor) { d.shadow, d.shadowErr = nil, ErrNoShadow }, "OFFLINE", "deviceOffline"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, store, door := googleHandler(t)
			if tc.setup != nil {
				tc.setup(store, door)
			}
			_, body := googleCall(t, h, "goog:sub-mom", tc.body)
			r := firstResult(t, body)
			if r["status"] != tc.status || r["errorCode"] != tc.code {
				t.Fatalf("got %v, want %s/%s", r, tc.status, tc.code)
			}
			if len(door.sent) != 0 || len(store.limits) != 0 {
				t.Fatalf("sent %d, limits %d: a refusal must not reach the door", len(door.sent), len(store.limits))
			}
		})
	}
}

func TestGoogleRateLimitIsBusy(t *testing.T) {
	h, store, door := googleHandler(t)
	store.limitErr = &LimitError{Rule: "cooldown", RetryAfter: 2 * time.Second}
	_, body := googleCall(t, h, "goog:sub-mom", execBody(0, ""))
	if r := firstResult(t, body); r["errorCode"] != "deviceBusy" || len(door.sent) != 0 {
		t.Fatalf("result %v, sent %d", r, len(door.sent))
	}
}

func TestGoogleOpenPINFlow(t *testing.T) {
	h, store, door := googleHandler(t)
	setPIN(t, store, "sub-mom", "4826")
	now := t0
	h.Now = func() time.Time { return now }
	open := func(pin string) map[string]any {
		_, body := googleCall(t, h, "goog:sub-mom", execBody(100, pin))
		return firstResult(t, body)
	}

	// Asked for the PIN first.
	if r := open(""); r["errorCode"] != "challengeNeeded" || challengeType(r) != "pinNeeded" {
		t.Fatalf("no PIN: %v", r)
	}
	// Wrong PINs ask again, then lock.
	for i := 1; i < maxPINFails; i++ {
		if r := open("1111"); challengeType(r) != "challengeFailedPinNeeded" {
			t.Fatalf("wrong PIN %d: %v", i, r)
		}
	}
	if r := open("0000"); r["errorCode"] != "tooManyFailedAttempts" {
		t.Fatalf("fifth wrong PIN: %v", r)
	}
	// Locked: even the right PIN is refused, and asking again doesn't help.
	if r := open("4826"); r["errorCode"] != "tooManyFailedAttempts" {
		t.Fatalf("right PIN while locked: %v", r)
	}
	if len(door.sent) != 0 {
		t.Fatalf("sent %d commands before a right PIN", len(door.sent))
	}
	// After the lockout the right PIN opens, and the count clears.
	now = now.Add(pinLockout + time.Second)
	door.shadow = doorShadow("CLOSED", now.Add(-time.Minute))
	if r := open("4826"); r["status"] != "PENDING" {
		t.Fatalf("right PIN after lockout: %v", r)
	}
	if len(door.sent) != 1 || store.people["sub-mom"].PINFails != 0 {
		t.Fatalf("sent %d, fails %d", len(door.sent), store.people["sub-mom"].PINFails)
	}
	var msg commandMessage
	_ = json.Unmarshal(door.sent[0].payload, &msg)
	if msg.Intent != "open" {
		t.Fatalf("intent %q", msg.Intent)
	}
}

func TestGoogleOpenWithoutAPINSet(t *testing.T) {
	h, _, door := googleHandler(t)
	_, body := googleCall(t, h, "goog:sub-mom", execBody(100, ""))
	if r := firstResult(t, body); r["status"] != "PENDING" || len(door.sent) != 1 {
		t.Fatalf("result %v, sent %d: no PIN set means no PIN asked", r, len(door.sent))
	}
}

func TestOldPINFailuresDontCount(t *testing.T) {
	h, store, _ := googleHandler(t)
	setPIN(t, store, "sub-mom", "4826")
	p := store.people["sub-mom"]
	p.PINFails, p.PINFailAt = maxPINFails-1, t0.Add(-pinLockout-time.Minute)
	_, body := googleCall(t, h, "goog:sub-mom", execBody(100, "1111"))
	if r := firstResult(t, body); challengeType(r) != "challengeFailedPinNeeded" || p.PINFails != 1 {
		t.Fatalf("result %v, fails %d: an old run of failures should start over", r, p.PINFails)
	}
}

func TestGoogleDisconnectIsAudited(t *testing.T) {
	h, store, _ := googleHandler(t)
	status, body := googleCall(t, h, "goog:sub-mom", `{"requestId":"d","inputs":[{"intent":"action.devices.DISCONNECT"}]}`)
	if status != 200 || len(body) != 0 {
		t.Fatalf("status %d body %v", status, body)
	}
	if len(store.adminLog) != 1 || store.adminLog[0].Action != "google.unlink" {
		t.Fatalf("audit %+v", store.adminLog)
	}
}

func TestGoogleBadRequest(t *testing.T) {
	h, _, _ := googleHandler(t)
	for _, b := range []string{"", "{}", `{"inputs":[]}`, "not json"} {
		if status, _ := googleCall(t, h, "goog:sub-mom", b); status != 400 {
			t.Errorf("body %q: status %d, want 400", b, status)
		}
	}
}

// -- PIN storage and the /me/google-pin route ---------------------------------------------

func TestPINHash(t *testing.T) {
	enc, err := HashPIN("4826")
	if err != nil {
		t.Fatal(err)
	}
	enc2, _ := HashPIN("4826")
	if enc == enc2 {
		t.Fatal("two hashes of one PIN should differ (salt)")
	}
	if !CheckPIN(enc, "4826") || CheckPIN(enc, "4827") || CheckPIN(enc, "") {
		t.Fatal("CheckPIN")
	}
	for _, bad := range []string{"", "x", "md5$1$a$b", strings.Replace(enc, "20000", "999", 1), enc[:len(enc)-4]} {
		if CheckPIN(bad, "4826") {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestPINRules(t *testing.T) {
	for pin, ok := range map[string]bool{
		"4826": true, "90210": true, "13572468": true,
		"123": false, "123456789": false, "12a4": false, " 4826": false,
		"1111": false, "1234": false, "9876": false, "45678": false,
	} {
		if got := pinProblem(pin) == ""; got != ok {
			t.Errorf("%q: ok=%v, want %v (%s)", pin, got, ok, pinProblem(pin))
		}
	}
}

func pinRequest(method, token, body string) events.APIGatewayV2HTTPRequest {
	req := request(method, "/me/google-pin", token, body)
	req.PathParameters = nil
	return req
}

func TestSetGooglePIN(t *testing.T) {
	h, store, _ := googleHandler(t)
	status, body, _ := call(t, h, pinRequest("PUT", "jwt:sub-mom", `{"pin":"4826"}`))
	if status != 200 || body["google_pin"] != true || !CheckPIN(store.people["sub-mom"].GooglePIN, "4826") {
		t.Fatalf("status %d body %v", status, body)
	}
	if store.adminLog[0].Action != "google_pin.set" || strings.Contains(store.adminLog[0].Detail, "4826") {
		t.Fatalf("audit %+v", store.adminLog[0])
	}
	_, me, _ := call(t, h, request("GET", "/me", "jwt:sub-mom", ""))
	if me["google_pin"] != true || me["google_home"] != true {
		t.Fatalf("/me %v", me)
	}

	for _, b := range []string{`{"pin":"1234"}`, `{"pin":4826}`, `{"pin":"4826","x":1}`, `{}`} {
		if status, _, _ := call(t, h, pinRequest("PUT", "jwt:sub-mom", b)); status != 400 {
			t.Errorf("%s: status %d, want 400", b, status)
		}
	}
	if status, _, _ := call(t, h, pinRequest("PUT", goodToken, `{"pin":"4826"}`)); status != 403 {
		t.Errorf("voice key setting a PIN: status %d, want 403", status)
	}

	status, body, _ = call(t, h, pinRequest("DELETE", "jwt:sub-mom", ""))
	if status != 200 || body["google_pin"] != false || store.people["sub-mom"].GooglePIN != "" {
		t.Fatalf("delete: status %d body %v", status, body)
	}
}
