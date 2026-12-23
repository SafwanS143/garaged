package api

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

// -- fake store: people, keys admin, events ------------------------------------------------

func (f *fakeStore) LookupPerson(_ context.Context, sub string) (*Person, error) {
	if f.failAll != nil {
		return nil, f.failAll
	}
	return f.people[sub], nil
}

func (f *fakeStore) ListTokens(context.Context) ([]Token, error) {
	var out []Token
	for h, t := range f.tokens {
		c := *t
		c.Hash = h
		out = append(out, c)
	}
	return out, nil
}

func (f *fakeStore) ListPeople(context.Context) ([]Person, error) {
	var out []Person
	for _, p := range f.people {
		out = append(out, *p)
	}
	return out, nil
}

func (f *fakeStore) PutToken(_ context.Context, t Token) error {
	f.tokens[t.Hash] = &t
	return nil
}

func (f *fakeStore) PutPerson(_ context.Context, p Person) error {
	f.people[p.Sub] = &p
	return nil
}

func (f *fakeStore) SetTokenStatus(_ context.Context, id, status string, _ time.Time) error {
	for _, t := range f.tokens {
		if t.ID == id && !t.Revoked {
			switch status {
			case StatusRevoked:
				t.Revoked = true
			case StatusRestricted:
				t.Restricted = true
			default:
				t.Restricted = false
			}
			return nil
		}
	}
	return ErrNotFound
}

func (f *fakeStore) SetPersonStatus(_ context.Context, sub, status string, _ time.Time) error {
	p := f.people[sub]
	if p == nil || p.Status == StatusRemoved {
		return ErrNotFound
	}
	p.Status = status
	return nil
}

func (f *fakeStore) SetGooglePIN(_ context.Context, sub, encoded string, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.people[sub]
	if p == nil || p.Status == StatusRemoved {
		return ErrNotFound
	}
	p.GooglePIN, p.PINFails = encoded, 0
	return nil
}

func (f *fakeStore) SetPINFailures(_ context.Context, sub string, fails int, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.people[sub]
	if p == nil {
		return ErrNotFound
	}
	p.PINFails, p.PINFailAt = fails, at
	return nil
}

func (f *fakeStore) AuditAdmin(_ context.Context, rec AdminRecord) error {
	f.adminLog = append(f.adminLog, rec)
	return nil
}

func (f *fakeStore) ListEvents(context.Context, string, int) ([]Event, error) {
	return f.events, nil
}

// fakeVerifier accepts "jwt:<sub>" and "jwt-admin:<sub>".
type fakeVerifier struct{}

func (fakeVerifier) Verify(_ context.Context, raw string) (*Claims, error) {
	switch {
	case strings.HasPrefix(raw, "jwt-admin:"):
		return &Claims{Sub: strings.TrimPrefix(raw, "jwt-admin:"), Groups: []string{OperatorGroup, AdminGroup}}, nil
	case strings.HasPrefix(raw, "jwt:"):
		return &Claims{Sub: strings.TrimPrefix(raw, "jwt:"), Groups: []string{OperatorGroup}}, nil
	}
	return nil, ErrBadJWT
}

type fakeDirectory struct {
	invited  []string
	disabled []string
	replaced []string
}

func (d *fakeDirectory) Invite(_ context.Context, email, _, _ string) (string, error) {
	if email == "taken@example.com" {
		return "", ErrExists
	}
	d.invited = append(d.invited, email)
	return "sub-new", nil
}

func (d *fakeDirectory) Replace(_ context.Context, email, _, _ string) (string, error) {
	d.replaced = append(d.replaced, email)
	return "sub-new", nil
}

func (d *fakeDirectory) Passkeys(_ context.Context, token string) (int, error) {
	if token == "jwt-admin:sub-me" {
		return 2, nil
	}
	return 0, errors.New("no scope")
}

func (d *fakeDirectory) Disable(_ context.Context, sub string) error {
	d.disabled = append(d.disabled, sub)
	return nil
}

func peopleHandler() (*Handler, *fakeStore, *fakeDoor, *fakeDirectory) {
	h, store, door := newHandler()
	dir := &fakeDirectory{}
	h.Verifier, h.Directory = fakeVerifier{}, dir
	store.people["sub-me"] = &Person{Sub: "sub-me", Name: "Safwan", Role: RoleAdmin, Status: StatusActive}
	store.people["sub-mom"] = &Person{Sub: "sub-mom", Name: "Mom", Role: RoleFamily, Status: StatusActive}
	return h, store, door, dir
}

// -- people sign in ----------------------------------------------------------------------

func TestPersonCommandIsSourcedToThem(t *testing.T) {
	h, store, door, _ := peopleHandler()
	status, body, _ := call(t, h, postCommand("jwt:sub-mom", `{"intent":"open"}`))
	if status != 202 {
		t.Fatalf("got %d %v", status, body)
	}
	var msg map[string]any
	_ = json.Unmarshal(door.sent[0].payload, &msg)
	if msg["source"] != "app (Mom)" || !piSourceRule.MatchString(msg["source"].(string)) {
		t.Fatalf("source %v", msg["source"])
	}
	if rec := store.audit[body["id"].(string)]; rec.Actor != "Mom" || rec.TokenID != "sub-mom" {
		t.Fatalf("audit %+v", rec)
	}
	if store.touched != 0 {
		t.Fatal("people have no last_used to touch")
	}
}

func TestPersonRefusals(t *testing.T) {
	cases := map[string]struct {
		token, status string
		want          int
		code          string
	}{
		"bad token":      {"nonsense", StatusActive, 401, "unauthorized"},
		"not set up":     {"jwt:sub-stranger", StatusActive, 403, "not_set_up"},
		"restricted":     {"jwt:sub-mom", StatusRestricted, 403, "restricted"},
		"removed":        {"jwt:sub-mom", StatusRemoved, 401, "unauthorized"},
		"family → admin": {"jwt:sub-mom", StatusActive, 403, "forbidden"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h, store, door, _ := peopleHandler()
			store.people["sub-mom"].Status = tc.status
			req := postCommand(tc.token, `{"intent":"open"}`)
			if name == "family → admin" {
				req = request("GET", "/admin/keys", tc.token, "")
			}
			status, body, _ := call(t, h, req)
			if status != tc.want || body["error"] != tc.code {
				t.Fatalf("got %d %v, want %d %s", status, body, tc.want, tc.code)
			}
			if len(door.sent) != 0 {
				t.Fatal("published")
			}
		})
	}
}

func TestRestrictedKeyIsRefusedAndAllowedAgain(t *testing.T) {
	h, store, door, _ := peopleHandler()
	store.tokens[HashToken(goodToken)].Restricted = true
	status, body, _ := call(t, h, postCommand(goodToken, `{"intent":"open"}`))
	if status != 403 || body["error"] != "restricted" {
		t.Fatalf("got %d %v", status, body)
	}
	status, _, _ = call(t, h, withPath(request("POST", "/admin/keys/{id}/{action}", "jwt-admin:sub-me", ""), "t-1", "allow"))
	if status != 200 {
		t.Fatalf("allow got %d", status)
	}
	if status, _, _ = call(t, h, postCommand(goodToken, `{"intent":"open"}`)); status != 202 || len(door.sent) != 1 {
		t.Fatalf("after allow got %d", status)
	}
}

func TestVoiceKeyNeverReachesAdmin(t *testing.T) {
	h, _, _, _ := peopleHandler()
	status, _, _ := call(t, h, request("GET", "/admin/keys", goodToken, ""))
	if status != 403 {
		t.Fatalf("got %d, want 403", status)
	}
}

func TestMe(t *testing.T) {
	h, _, _, _ := peopleHandler()
	_, body, _ := call(t, h, request("GET", "/me", "jwt-admin:sub-me", ""))
	if body["name"] != "Safwan" || body["admin"] != true || body["kind"] != "person" || body["passkeys"] != float64(2) {
		t.Fatalf("me = %v", body)
	}
	if _, body, _ = call(t, h, request("GET", "/me", "jwt:sub-mom", "")); body["passkeys"] != nil {
		t.Fatalf("passkeys should be null when Cognito won't say: %v", body)
	}
}

// -- admin: keys -------------------------------------------------------------------------

func TestCreateKeyShowsTheSecretOnceAndItWorks(t *testing.T) {
	h, store, door, _ := peopleHandler()
	status, body, _ := call(t, h, request("POST", "/admin/keys", "jwt-admin:sub-me", `{"name":"Dad’s iPad","scope":"close-only"}`))
	if status != 201 {
		t.Fatalf("got %d %v", status, body)
	}
	secret, _ := body["secret"].(string)
	if !validKey(secret) || body["name"] != "Dad's iPad" {
		t.Fatalf("body %v", body)
	}
	if stored := store.tokens[HashToken(secret)]; stored == nil || stored.Scope != "close-only" {
		t.Fatal("key not stored by hash")
	}
	if status, _, _ := call(t, h, postCommand(secret, `{"intent":"close"}`)); status != 202 {
		t.Fatalf("new key got %d", status)
	}
	if status, _, _ := call(t, h, postCommand(secret, `{"intent":"open"}`)); status != 403 {
		t.Fatalf("close-only key opened: %d", status)
	}
	_ = door
	_, list, _ := call(t, h, request("GET", "/admin/keys", "jwt-admin:sub-me", ""))
	if strings.Contains(mustJSON(list), secret) || strings.Contains(mustJSON(list), HashToken(secret)) {
		t.Fatal("list leaks the secret or its hash")
	}
	if len(store.adminLog) != 1 || store.adminLog[0].Action != "key.create" {
		t.Fatalf("admin log %+v", store.adminLog)
	}
}

func TestBadKeyNames(t *testing.T) {
	h, _, _, _ := peopleHandler()
	for _, body := range []string{`{"name":""}`, `{"name":"a<script>"}`, `{"name":"x","scope":"admin"}`, `not json`} {
		if status, _, _ := call(t, h, request("POST", "/admin/keys", "jwt-admin:sub-me", body)); status != 400 {
			t.Errorf("%s: got %d", body, status)
		}
	}
}

func TestRevokedKeyCantBeAllowed(t *testing.T) {
	h, _, _, _ := peopleHandler()
	call(t, h, withPath(request("POST", "/admin/keys/{id}/{action}", "jwt-admin:sub-me", ""), "t-1", "revoke"))
	status, _, _ := call(t, h, withPath(request("POST", "/admin/keys/{id}/{action}", "jwt-admin:sub-me", ""), "t-1", "allow"))
	if status != 404 {
		t.Fatalf("got %d, want 404", status)
	}
	if status, _, _ := call(t, h, postCommand(goodToken, `{"intent":"open"}`)); status != 401 {
		t.Fatalf("revoked key got %d", status)
	}
}

// -- admin: people -----------------------------------------------------------------------

func TestInviteAndRemove(t *testing.T) {
	h, store, _, dir := peopleHandler()
	store.people["sub-taken"] = &Person{Sub: "sub-taken", Name: "T", Email: "taken@example.com", Role: RoleFamily, Status: StatusActive}
	status, body, _ := call(t, h, request("POST", "/admin/people", "jwt-admin:sub-me", `{"name":"Dad","email":" Dad@Example.com "}`))
	if status != 201 || dir.invited[0] != "dad@example.com" || store.people["sub-new"].Role != RoleFamily {
		t.Fatalf("got %d %v", status, body)
	}
	if status, _, _ := call(t, h, request("POST", "/admin/people", "jwt-admin:sub-me", `{"name":"X","email":"taken@example.com"}`)); status != 409 {
		t.Fatalf("duplicate got %d", status)
	}
	status, _, _ = call(t, h, withPath(request("POST", "/admin/people/{id}/{action}", "jwt-admin:sub-me", ""), "sub-new", "remove"))
	if status != 200 || dir.disabled[0] != "sub-new" || store.people["sub-new"].Status != StatusRemoved {
		t.Fatalf("remove got %d", status)
	}
}

func TestCantRestrictYourself(t *testing.T) {
	h, _, _, _ := peopleHandler()
	status, _, _ := call(t, h, withPath(request("POST", "/admin/people/{id}/{action}", "jwt-admin:sub-me", ""), "sub-me", "restrict"))
	if status != 400 {
		t.Fatalf("got %d", status)
	}
}

func TestEventsNewestFirst(t *testing.T) {
	h, store, _, _ := peopleHandler()
	store.events = []Event{{At: 1, Kind: "state", State: "OPEN"}, {At: 3, Kind: "view", Source: "app (Mom)"}, {At: 2, Kind: "state", State: "CLOSED"}}
	_, body, _ := call(t, h, request("GET", "/doors/{door}/events", "jwt:sub-mom", ""))
	evs := body["events"].([]any)
	if evs[0].(map[string]any)["at"] != float64(3) || evs[2].(map[string]any)["at"] != float64(1) {
		t.Fatalf("events %v", evs)
	}
}

// -- JWT verifier ------------------------------------------------------------------------

func TestJWTVerifier(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	jwks := map[string]any{"keys": []map[string]string{{
		"kid": "k1", "kty": "RSA", "alg": "RS256", "use": "sig",
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}}}
	fetches := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		_ = json.NewEncoder(w).Encode(jwks)
	}))
	defer srv.Close()
	v := &JWTVerifier{Issuer: srv.URL, ClientID: "client", HTTP: srv.Client(), Now: func() time.Time { return t0 }}

	sign := func(kid string, claims map[string]any, k *rsa.PrivateKey) string {
		h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"` + kid + `"}`))
		p := base64.RawURLEncoding.EncodeToString([]byte(mustJSON(claims)))
		sum := sha256.Sum256([]byte(h + "." + p))
		sig, _ := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, sum[:])
		return h + "." + p + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	good := map[string]any{"sub": "s1", "iss": srv.URL, "token_use": "access", "client_id": "client",
		"exp": t0.Add(time.Hour).Unix(), "cognito:groups": []string{AdminGroup}}
	c, err := v.Verify(context.Background(), sign("k1", good, key))
	if err != nil || c.Sub != "s1" || !c.InGroup(AdminGroup) {
		t.Fatalf("good token: %v %+v", err, c)
	}

	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	with := func(k string, v any) map[string]any {
		m := map[string]any{}
		for a, b := range good {
			m[a] = b
		}
		m[k] = v
		return m
	}
	bad := map[string]string{
		"forged":       sign("k1", good, other),
		"expired":      sign("k1", with("exp", t0.Add(-time.Second).Unix()), key),
		"id token":     sign("k1", with("token_use", "id"), key),
		"other client": sign("k1", with("client_id", "x"), key),
		"other pool":   sign("k1", with("iss", "https://evil"), key),
		"unknown kid":  sign("k9", good, key),
		"garbage":      "a.b.c",
	}
	for name, tok := range bad {
		if _, err := v.Verify(context.Background(), tok); err != ErrBadJWT {
			t.Errorf("%s: err %v, want ErrBadJWT", name, err)
		}
	}
	if fetches != 1 {
		t.Errorf("fetched the keys %d times, want 1 (an unknown kid refetches at most once a minute)", fetches)
	}
}

// -- helpers -----------------------------------------------------------------------------

func withPath(r events.APIGatewayV2HTTPRequest, id, action string) events.APIGatewayV2HTTPRequest {
	r.PathParameters = map[string]string{"id": id, "action": action}
	return r
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
