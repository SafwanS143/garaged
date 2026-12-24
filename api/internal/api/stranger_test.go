package api

import (
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Every route in infra/main/api.tf. API Gateway has no authorizer on any of
// them (the Lambda checks), so this list is what a stranger can reach.
var allRoutes = []string{
	"DELETE /admin/people/{id}/lan-keys/{key}",
	"DELETE /me/google-pin",
	"DELETE /me/lan-keys/{id}",
	"DELETE /push/subscriptions/{id}",
	"GET /admin/keys",
	"GET /admin/people",
	"GET /doors/{door}/commands/{id}",
	"GET /doors/{door}/detections/{id}/photo",
	"GET /doors/{door}/events",
	"GET /doors/{door}/health/travel",
	"GET /doors/{door}/settings",
	"GET /doors/{door}/snapshots/{id}",
	"GET /doors/{door}/status",
	"GET /me",
	"GET /push/key",
	"POST /admin/keys",
	"POST /admin/keys/{id}/{action}",
	"POST /admin/people",
	"POST /admin/people/{id}/{action}",
	"POST /doors/{door}/commands",
	"POST /doors/{door}/health/travel/baseline",
	"POST /doors/{door}/live",
	"POST /doors/{door}/snapshots",
	"POST /google/fulfillment",
	"POST /me/lan-keys",
	"POST /push/subscriptions",
	"POST /push/test",
	"PUT /doors/{door}/settings",
	"PUT /me/cat-alerts",
	"PUT /me/google-pin",
}

// TestStrangersGetNothing: someone with no key, a made-up key, or a forged or
// misused token, on every route. Nothing may reach the door, the audit log,
// the rate limits or the admin data, and the answer is always a refusal.
func TestStrangersGetNothing(t *testing.T) {
	poolKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	attacker, _ := rsa.GenerateKey(rand.Reader, 2048)
	jwks := map[string]any{"keys": []map[string]string{{
		"kid": "pool1", "kty": "RSA", "alg": "RS256", "use": "sig",
		"n": base64.RawURLEncoding.EncodeToString(poolKey.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(poolKey.E)).Bytes()),
	}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jwks)
	}))
	defer srv.Close()

	b64 := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	admin := map[string]any{"sub": "s-admin", "iss": srv.URL, "token_use": "access", "client_id": "pwa",
		"exp": t0.Add(time.Hour).Unix(), "cognito:groups": []string{AdminGroup}, "username": "s-admin"}
	with := func(k string, v any) map[string]any {
		m := map[string]any{}
		for a, b := range admin {
			m[a] = b
		}
		m[k] = v
		return m
	}
	rs := func(kid string, claims map[string]any, k *rsa.PrivateKey) string {
		h, p := b64(`{"alg":"RS256","kid":"`+kid+`"}`), b64(mustJSON(claims))
		sum := sha256.Sum256([]byte(h + "." + p))
		sig, _ := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, sum[:])
		return h + "." + p + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	hs := func(claims map[string]any) string {
		h, p := b64(`{"alg":"HS256","kid":"pool1"}`), b64(mustJSON(claims))
		m := hmac.New(sha256.New, []byte("secret"))
		m.Write([]byte(h + "." + p))
		return h + "." + p + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
	}
	// The public key itself as the HMAC secret: the classic RS256 -> HS256 confusion.
	pub, _ := json.Marshal(jwks)
	confused := func() string {
		h, p := b64(`{"alg":"HS256","kid":"pool1"}`), b64(mustJSON(admin))
		m := hmac.New(sha256.New, pub)
		m.Write([]byte(h + "." + p))
		return h + "." + p + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
	}()

	attacks := map[string]string{
		"no header":               "",
		"garbage":                 "Bearer hello",
		"made-up voice key":       "Bearer gdt_" + "Zm9yZ2VkLWtleS1mb3ItdGhlLWdhcmFnZS1kb29yLXh4eA"[:43],
		"alg none":                "Bearer " + b64(`{"alg":"none","kid":"pool1"}`) + "." + b64(mustJSON(admin)) + ".",
		"HS256 guessed secret":    "Bearer " + hs(admin),
		"HS256 with public key":   "Bearer " + confused,
		"attacker's RSA key":      "Bearer " + rs("pool1", admin, attacker),
		"expired, really signed":  "Bearer " + rs("pool1", with("exp", t0.Add(-time.Minute).Unix()), poolKey),
		"ID token, really signed": "Bearer " + rs("pool1", with("token_use", "id"), poolKey),
		"Google token on the app": "Bearer " + rs("pool1", with("client_id", "google"), poolKey),
		"other pool":              "Bearer " + rs("pool1", with("iss", "https://cognito-idp.ca-central-1.amazonaws.com/evil"), poolKey),
	}

	for _, route := range allRoutes {
		for name, header := range attacks {
			if name == "Google token on the app" && route == "POST /google/fulfillment" {
				continue // that's a real Google token on its own route: allowed (google_test.go)
			}
			h, store, door := newHandler()
			h.Verifier = &JWTVerifier{Issuer: srv.URL, ClientID: "pwa", HTTP: srv.Client(), Now: func() time.Time { return t0 }}
			h.Google = &JWTVerifier{Issuer: srv.URL, ClientID: "google", HTTP: srv.Client(), Now: func() time.Time { return t0 }}
			// The person the forged tokens claim to be really exists, as an admin.
			store.people["s-admin"] = &Person{Sub: "s-admin", Name: "Safwan", Role: RoleAdmin, Status: StatusActive}
			tokensBefore := len(store.tokens)

			req := request("", "", "", `{"intent":"open","name":"x","email":"a@example.com","open_alert_min":15,"pin":"4826",`+
				`"inputs":[{"intent":"action.devices.EXECUTE","payload":{"commands":[{"devices":[{"id":"door-1"}],`+
				`"execution":[{"command":"action.devices.commands.OpenClose","params":{"openPercent":100}}]}]}}]}`)
			req.RouteKey = route
			req.PathParameters = map[string]string{"door": "1", "id": "t-1", "action": "revoke"}
			if header != "" {
				req.Headers["authorization"] = header
			}
			resp, err := h.Handle(context.Background(), req)
			if err != nil {
				t.Fatalf("%s / %s: error %v", route, name, err)
			}
			if resp.StatusCode != 401 {
				t.Errorf("%s / %s: got %d %s, want 401", route, name, resp.StatusCode, resp.Body)
			}
			if len(door.sent) != 0 || len(store.audit) != 0 || len(store.limits) != 0 ||
				len(store.adminLog) != 0 || len(store.tokens) != tokensBefore || len(store.people) != 1 {
				t.Errorf("%s / %s: a stranger changed something", route, name)
			}
		}
	}
}
