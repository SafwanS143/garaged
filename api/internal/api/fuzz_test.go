package api

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Fuzz tests. `go test` runs the seeds below; to search for more:
//
//	go test ./internal/api -run '^$' -fuzz FuzzAnyRequest -fuzztime 60s

// FuzzAnyRequest: a signed-in admin (who gets past every check at the door)
// sends anything at all to any route. Never a panic (that's a 502 with no
// reason), never a 5xx, always JSON, and whatever is sent to the Pi is
// something the Pi would accept.
func FuzzAnyRequest(f *testing.F) {
	for i := range allRoutes {
		f.Add(uint8(i), `{"intent":"open"}`, "t-1", "restrict", false)
	}
	for _, body := range []string{
		"", "null", "[]", "{", `{"intent":null}`, `{"intent":"open","confirm_motion":"yes"}`,
		strings.Repeat("[", 900), `{"name":"` + strings.Repeat("a", 900) + `"}`,
		`{"inputs":[{"intent":"action.devices.EXECUTE","payload":null}]}`,
		`{"inputs":[{"intent":"action.devices.EXECUTE","payload":{"commands":[{"devices":[{}],"execution":[{}]}]}}]}`,
		`{"endpoint":"https://fcm.googleapis.com/x","keys":{"p256dh":"","auth":""}}`,
		`{"open_alert_min":1e999}`, `{"hours":"25:00-1:00"}`, `{"id":"","spki":""}`,
	} {
		for i := range allRoutes {
			f.Add(uint8(i), body, "", "", false)
		}
	}
	f.Add(uint8(0), "not base64!", "x", "y", true)

	f.Fuzz(func(t *testing.T, n uint8, body, id, action string, encoded bool) {
		h, _, door := everythingOn(t)
		route := allRoutes[int(n)%len(allRoutes)]
		method, path, _ := strings.Cut(route, " ")
		token := "jwt-admin:sub-me"
		if access[route] == googleOnly {
			token = "goog:sub-mom"
		}
		req := request(method, path, token, body)
		req.PathParameters = map[string]string{"door": "1", "id": id, "key": id, "action": action}
		req.IsBase64Encoded = encoded
		status, _, headers := call(t, h, req) // fails unless the body is JSON
		if status >= 500 {
			t.Errorf("%s with %q: %d", route, body, status)
		}
		if headers["X-Content-Type-Options"] != "nosniff" || headers["Cache-Control"] != "no-store" {
			t.Errorf("%s: headers %v", route, headers)
		}
		for _, m := range door.sent {
			var cmd commandMessage
			if err := json.Unmarshal(m.payload, &cmd); err != nil || !piIDRule.MatchString(cmd.ID) {
				t.Errorf("%s sent the Pi %s", route, m.payload)
			}
			if m.topic == "garage/door-1/commands" && (!intents[cmd.Intent] || !piSourceRule.MatchString(cmd.Source)) {
				t.Errorf("%s sent the Pi %s", route, m.payload)
			}
		}
	})
}

// FuzzJWT: nothing but the pool's own signature over exactly these bytes gets
// in. The seeds are a good token, and small changes to it.
func FuzzJWT(f *testing.F) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		f.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	signed := b64([]byte(`{"alg":"RS256","kid":"k1"}`)) + "." + b64([]byte(mustJSON(map[string]any{
		"sub": "s1", "iss": "pool", "token_use": "access", "client_id": "pwa", "exp": t0.Add(time.Hour).Unix(),
		"cognito:groups": []string{OperatorGroup},
	})))
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		f.Fatal(err)
	}
	good := signed + "." + b64(sig)
	verify := func(raw string) (*Claims, error) {
		v := &JWTVerifier{Issuer: "pool", ClientID: "pwa", Now: func() time.Time { return t0 },
			keys: map[string]*rsa.PublicKey{"k1": &key.PublicKey}, fetched: t0}
		return v.Verify(context.Background(), raw)
	}
	if c, err := verify(good); err != nil || c.Sub != "s1" {
		f.Fatalf("the good token: %v %v", c, err)
	}

	admin := b64([]byte(`{"sub":"s1","iss":"pool","token_use":"access","client_id":"pwa","exp":9999999999,"cognito:groups":["garage-admins"]}`))
	parts := strings.Split(good, ".")
	f.Add(good)
	f.Add(parts[0] + "." + admin + "." + parts[2])
	f.Add(parts[0] + "." + parts[1] + ".")
	f.Add(parts[0] + "." + parts[1] + "." + b64(make([]byte, 256)))
	f.Add(b64([]byte(`{"alg":"none","kid":"k1"}`)) + "." + admin + ".")
	f.Add(good + ".x")
	f.Add("..")
	f.Fuzz(func(t *testing.T, raw string) {
		if _, err := verify(raw); err != nil {
			return
		}
		// The signature's last character has spare bits, and Go's base64 skips
		// line breaks: other spellings of the same signature are fine.
		got := strings.Split(strings.NewReplacer("\r", "", "\n", "").Replace(raw), ".")
		if got[0] != parts[0] || got[1] != parts[1] {
			t.Fatalf("accepted a token the pool never signed: %q", raw)
		}
	})
}
