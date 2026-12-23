package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

// The Pi's own rules (device/garaged/cloud.py): a command must pass these.
var (
	piIDRule     = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)
	piSourceRule = regexp.MustCompile(`^[A-Za-z0-9 _.:()'-]{1,64}$`)
)

const goodToken = "gdt_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

var t0 = time.Date(2026, 12, 10, 18, 30, 0, 0, time.UTC)

// -- fakes -------------------------------------------------------------------------------

type fakeStore struct {
	mu       sync.Mutex
	tokens   map[string]*Token
	audit    map[string]*CommandRecord
	acks     map[string]*Ack
	limits   []*Limit
	limitErr *LimitError // returned by StartCommand when a limit is given
	failAll  error
	touched  int
	people   map[string]*Person
	events   []Event
	adminLog []AdminRecord
	lanProbe *LanProbe
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		tokens: map[string]*Token{
			HashToken(goodToken): {ID: "t-1", Name: "Safwan's iPhone", Owner: "Safwan", Scope: "operate"},
		},
		audit:  map[string]*CommandRecord{},
		acks:   map[string]*Ack{},
		people: map[string]*Person{},
	}
}

func (f *fakeStore) LookupToken(_ context.Context, hash string) (*Token, error) {
	if f.failAll != nil {
		return nil, f.failAll
	}
	return f.tokens[hash], nil
}

func (f *fakeStore) TouchToken(context.Context, string, time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.touched++
	return nil
}

func (f *fakeStore) StartCommand(_ context.Context, rec CommandRecord, limit *Limit) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if limit != nil {
		f.limits = append(f.limits, limit)
		if f.limitErr != nil {
			return f.limitErr
		}
	}
	if _, dup := f.audit[rec.ID]; dup {
		return errors.New("duplicate id")
	}
	f.audit[rec.ID] = &rec
	return nil
}

func (f *fakeStore) SetOutcome(_ context.Context, id, outcome string, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.audit[id].Outcome = outcome
	f.audit[id].PublishedAt = at
	return nil
}

func (f *fakeStore) GetCommand(_ context.Context, id string) (*CommandRecord, *Ack, error) {
	return f.audit[id], f.acks[id], nil
}

type published struct {
	topic   string
	payload []byte
}

type fakeDoor struct {
	sent       []published
	retained   []published
	publishErr error
	shadow     []byte
	shadowErr  error
}

func (d *fakeDoor) Publish(_ context.Context, topic string, payload []byte) error {
	if d.publishErr != nil {
		return d.publishErr
	}
	d.sent = append(d.sent, published{topic, payload})
	return nil
}

func (d *fakeDoor) PublishRetained(_ context.Context, topic string, payload []byte) error {
	if d.publishErr != nil {
		return d.publishErr
	}
	d.retained = append(d.retained, published{topic, payload})
	return nil
}

func (d *fakeDoor) Shadow(context.Context) ([]byte, error) {
	return d.shadow, d.shadowErr
}

type fakePhotos struct {
	err  error
	puts []string
}

func (p *fakePhotos) UploadURL(_ context.Context, key string, ttl time.Duration) (string, error) {
	p.puts = append(p.puts, key)
	return "https://bucket.s3.ca-central-1.amazonaws.com/" + key + "?X-Amz-Expires=" + strconv.Itoa(int(ttl.Seconds())), p.err
}

func (p *fakePhotos) ViewURL(_ context.Context, key string, ttl time.Duration) (string, error) {
	return "https://bucket.s3.ca-central-1.amazonaws.com/" + key + "?get&X-Amz-Expires=" + strconv.Itoa(int(ttl.Seconds())), p.err
}

func newHandler() (*Handler, *fakeStore, *fakeDoor) {
	store, door := newFakeStore(), &fakeDoor{}
	ids := 0
	h := &Handler{
		Cfg:    DefaultConfig(),
		Store:  store,
		Door:   door,
		Photos: &fakePhotos{},
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return t0 },
		Sleep:  func(context.Context, time.Duration) error { return nil },
		NewID:  func() string { ids++; return "c-test-" + string(rune('0'+ids)) },
	}
	return h, store, door
}

func request(method, path, token, body string) events.APIGatewayV2HTTPRequest {
	req := events.APIGatewayV2HTTPRequest{
		RouteKey:       method + " " + path,
		PathParameters: map[string]string{"door": "1"},
		Headers:        map[string]string{},
		Body:           body,
	}
	req.RequestContext.TimeEpoch = t0.Add(-40 * time.Millisecond).UnixMilli()
	req.RequestContext.HTTP.SourceIP = "203.0.113.7"
	if token != "" {
		req.Headers["authorization"] = "Bearer " + token
	}
	return req
}

func postCommand(token, body string) events.APIGatewayV2HTTPRequest {
	return request("POST", "/doors/{door}/commands", token, body)
}

func call(t *testing.T, h *Handler, req events.APIGatewayV2HTTPRequest) (int, map[string]any, map[string]string) {
	t.Helper()
	resp, err := h.Handle(context.Background(), req)
	if err != nil {
		t.Fatalf("Handle returned an error: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(resp.Body), &body); err != nil {
		t.Fatalf("body isn't JSON: %q", resp.Body)
	}
	return resp.StatusCode, body, resp.Headers
}

// -- auth --------------------------------------------------------------------------------

func TestAuthRefusals(t *testing.T) {
	revoked := "gdt_BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	cases := map[string]string{
		"no header":     "",
		"wrong scheme":  "Basic " + goodToken,
		"wrong prefix":  "Bearer xyz_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"too short":     "Bearer gdt_AAAA",
		"bad character": "Bearer gdt_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA$",
		"unknown":       "Bearer gdt_CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC",
		"revoked":       "Bearer " + revoked,
	}
	for name, header := range cases {
		t.Run(name, func(t *testing.T) {
			h, store, door := newHandler()
			store.tokens[HashToken(revoked)] = &Token{ID: "t-2", Name: "Old phone", Scope: "operate", Revoked: true}
			req := postCommand("", `{"intent":"open"}`)
			if header != "" {
				req.Headers["authorization"] = header
			}
			status, body, _ := call(t, h, req)
			if status != 401 || body["error"] != "unauthorized" {
				t.Fatalf("got %d %v, want 401 unauthorized", status, body)
			}
			if len(door.sent) != 0 || len(store.audit) != 0 || len(store.limits) != 0 {
				t.Fatal("an unauthenticated request must not publish, audit or use a rate-limit slot")
			}
		})
	}
}

func TestTokenLookupFailureIs502(t *testing.T) {
	h, store, _ := newHandler()
	store.failAll = errors.New("dynamodb down")
	status, _, _ := call(t, h, postCommand(goodToken, `{"intent":"open"}`))
	if status != 502 {
		t.Fatalf("got %d, want 502", status)
	}
}

func TestHashMatchesTokensScript(t *testing.T) {
	// scripts/tokens.py stores hashlib.sha256(token.encode()).hexdigest();
	// this value came from Python.
	got := HashToken("gdt_test")
	want := "c2e862a649b52dee6b666c4bc7e696f869d839a5b0f3ab448573ffc6235dc873"
	if got != want {
		t.Fatalf("HashToken = %q, want %q (what scripts/tokens.py stores)", got, want)
	}
}

// -- POST /doors/1/commands ----------------------------------------------------------------

func TestCommandIsPublishedInThePisFormat(t *testing.T) {
	h, store, door := newHandler()
	status, body, _ := call(t, h, postCommand(goodToken, `{"intent":"close"}`))
	if status != 202 || body["status"] != "sent" || body["intent"] != "close" {
		t.Fatalf("got %d %v, want 202 sent", status, body)
	}
	if len(door.sent) != 1 || door.sent[0].topic != "garage/door-1/commands" {
		t.Fatalf("published %v, want one message on garage/door-1/commands", door.sent)
	}

	var msg map[string]any
	if err := json.Unmarshal(door.sent[0].payload, &msg); err != nil {
		t.Fatal(err)
	}
	id, _ := msg["id"].(string)
	source, _ := msg["source"].(string)
	switch {
	case !piIDRule.MatchString(id):
		t.Errorf("id %q breaks the Pi's id rule", id)
	case msg["intent"] != "close":
		t.Errorf("intent %v", msg["intent"])
	case msg["issued_at"] != float64(t0.UnixMilli())/1000:
		t.Errorf("issued_at %v, want unix seconds %v", msg["issued_at"], float64(t0.Unix()))
	case msg["ttl"] != float64(10):
		t.Errorf("ttl %v, want 10", msg["ttl"])
	case msg["api_at"] != float64(t0.Add(-40*time.Millisecond).UnixMilli())/1000:
		t.Errorf("api_at %v, want when API Gateway got the request", msg["api_at"])
	case len(msg) != 6:
		t.Errorf("message has %d fields, want 6 (id, intent, issued_at, ttl, source, api_at): %v", len(msg), msg)
	case source != "voice (Safwan's iPhone)" || !piSourceRule.MatchString(source):
		t.Errorf("source %q", source)
	}

	rec := store.audit[id]
	if rec == nil {
		t.Fatal("command not in the audit log")
	}
	if rec.Outcome != OutcomeSent || !rec.PublishedAt.Equal(t0) || rec.TokenID != "t-1" || rec.IP != "203.0.113.7" {
		t.Errorf("audit record %+v", rec)
	}
	if !rec.APIAt.Equal(t0.Add(-40 * time.Millisecond)) {
		t.Errorf("api_at %v, want API Gateway's request time", rec.APIAt)
	}
	if store.touched != 1 {
		t.Errorf("token last_used not updated")
	}
}

func TestCommandIsRateLimited(t *testing.T) {
	h, store, _ := newHandler()
	call(t, h, postCommand(goodToken, `{"intent":"open"}`))
	lim := store.limits[0]
	if lim.Door != "1" || lim.Cooldown != 3*time.Second || lim.HourlyMax != 20 || lim.Now != t0 {
		t.Fatalf("limit %+v, want door 1, 3 s, 20/hour", lim)
	}
}

func TestRateLimitedCommandIs429AndAudited(t *testing.T) {
	h, store, door := newHandler()
	store.limitErr = &LimitError{Rule: "cooldown", RetryAfter: 1200 * time.Millisecond}
	status, body, headers := call(t, h, postCommand(goodToken, `{"intent":"open"}`))
	if status != 429 || body["error"] != "rate_limited" {
		t.Fatalf("got %d %v, want 429", status, body)
	}
	if headers["Retry-After"] != "2" {
		t.Errorf("Retry-After %q, want 2 (1.2 s rounded up)", headers["Retry-After"])
	}
	if len(door.sent) != 0 {
		t.Fatal("a rate-limited command must not be published")
	}
	rec := store.audit["c-test-1"]
	if rec == nil || rec.Outcome != OutcomeRateLimited || rec.Detail != "cooldown" {
		t.Fatalf("audit %+v, want rate_limited", rec)
	}
}

func TestStopIsNeverRateLimited(t *testing.T) {
	h, store, door := newHandler()
	store.limitErr = &LimitError{Rule: "cooldown", RetryAfter: time.Second}
	status, _, _ := call(t, h, postCommand(goodToken, `{"intent":"stop"}`))
	if status != 202 || len(door.sent) != 1 {
		t.Fatalf("stop got %d, want 202 and a publish", status)
	}
	if len(store.limits) != 0 {
		t.Fatal("stop must not take a rate-limit slot")
	}
}

func TestBadCommandBodies(t *testing.T) {
	for name, body := range map[string]string{
		"not json":       `open`,
		"unknown intent": `{"intent":"toggle"}`,
		"no intent":      `{}`,
		"too big":        `{"intent":"open","pad":"` + strings.Repeat("x", 2000) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			h, store, door := newHandler()
			status, _, _ := call(t, h, postCommand(goodToken, body))
			if status != 400 || len(door.sent) != 0 || len(store.limits) != 0 {
				t.Fatalf("got %d, want 400 with nothing sent", status)
			}
		})
	}
}

func TestBase64Body(t *testing.T) {
	h, _, door := newHandler()
	req := postCommand(goodToken, base64.StdEncoding.EncodeToString([]byte(`{"intent":"open"}`)))
	req.IsBase64Encoded = true
	if status, _, _ := call(t, h, req); status != 202 || len(door.sent) != 1 {
		t.Fatalf("got %d, want 202", status)
	}
}

func TestCloseOnlyTokenCantOpen(t *testing.T) {
	h, store, door := newHandler()
	tok := "gdt_DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD"
	store.tokens[HashToken(tok)] = &Token{ID: "t-3", Name: "Dad's iPhone", Scope: "close-only"}

	status, _, _ := call(t, h, postCommand(tok, `{"intent":"open"}`))
	if status != 403 || len(door.sent) != 0 {
		t.Fatalf("open got %d, want 403 and nothing sent", status)
	}
	if rec := store.audit["c-test-1"]; rec == nil || rec.Outcome != OutcomeForbidden {
		t.Fatalf("forbidden attempt not audited: %+v", rec)
	}
	if status, _, _ := call(t, h, postCommand(tok, `{"intent":"close"}`)); status != 202 {
		t.Fatalf("close got %d, want 202", status)
	}
}

func TestUnknownScopeCanDoNothing(t *testing.T) {
	h, store, _ := newHandler()
	store.tokens[HashToken(goodToken)].Scope = "admin"
	if status, _, _ := call(t, h, postCommand(goodToken, `{"intent":"close"}`)); status != 403 {
		t.Fatalf("got %d, want 403", status)
	}
}

func TestPublishFailureIs502AndAudited(t *testing.T) {
	h, store, door := newHandler()
	door.publishErr = errors.New("iot down")
	status, _, _ := call(t, h, postCommand(goodToken, `{"intent":"open"}`))
	if status != 502 {
		t.Fatalf("got %d, want 502", status)
	}
	if rec := store.audit["c-test-1"]; rec == nil || rec.Outcome != OutcomePublishFailed {
		t.Fatalf("audit %+v, want publish_failed", rec)
	}
}

func TestOtherDoorIs404(t *testing.T) {
	h, _, door := newHandler()
	req := postCommand(goodToken, `{"intent":"open"}`)
	req.PathParameters["door"] = "2"
	if status, _, _ := call(t, h, req); status != 404 || len(door.sent) != 0 {
		t.Fatalf("got %d, want 404", status)
	}
}

// -- GET /doors/1/status ---------------------------------------------------------------------

func shadowAt(reportedAt time.Time) []byte {
	return []byte(`{"state":{"reported":{"state":"OPEN","state_since":` +
		jsonNum(reportedAt.Add(-30*time.Minute)) + `,"source":"local","reason":"arrived",` +
		`"reeds":{"closed":false,"open":true},"reported_at":` + jsonNum(reportedAt) + `}},"version":7}`)
}

func jsonNum(t time.Time) string {
	b, _ := json.Marshal(unixSeconds(t))
	return string(b)
}

func TestStatus(t *testing.T) {
	h, _, door := newHandler()
	door.shadow = shadowAt(t0.Add(-2 * time.Minute))
	status, body, _ := call(t, h, request("GET", "/doors/{door}/status", goodToken, ""))
	if status != 200 || body["state"] != "OPEN" || body["online"] != true || body["source"] != "local" {
		t.Fatalf("got %d %v", status, body)
	}
	if body["for_s"] != float64(32*60) {
		t.Errorf("for_s %v, want 1920", body["for_s"])
	}
}

func TestStatusStaleShadowIsOffline(t *testing.T) {
	h, _, door := newHandler()
	door.shadow = shadowAt(t0.Add(-12 * time.Minute))
	_, body, _ := call(t, h, request("GET", "/doors/{door}/status", goodToken, ""))
	if body["online"] != false {
		t.Fatalf("online %v, want false after 12 min without a report", body["online"])
	}
}

func TestStatusWithoutShadow(t *testing.T) {
	h, _, door := newHandler()
	door.shadowErr = ErrNoShadow
	if status, _, _ := call(t, h, request("GET", "/doors/{door}/status", goodToken, "")); status != 503 {
		t.Fatalf("got %d, want 503", status)
	}
}

// -- GET /doors/1/commands/{id} ----------------------------------------------------------------

func TestCommandResultWithAck(t *testing.T) {
	h, store, _ := newHandler()
	call(t, h, postCommand(goodToken, `{"intent":"open"}`))
	piGot := unixSeconds(t0.Add(70 * time.Millisecond))
	store.acks["c-test-1"] = &Ack{OK: true, Code: "pressed", Message: "opening", State: "OPENING",
		ReceivedAt: piGot, DoneAt: piGot + 0.402}

	req := request("GET", "/doors/{door}/commands/{id}", goodToken, "")
	req.PathParameters["id"] = "c-test-1"
	status, body, _ := call(t, h, req)
	if status != 200 || body["status"] != "sent" {
		t.Fatalf("got %d %v", status, body)
	}
	ack := body["ack"].(map[string]any)
	timings := body["timings"].(map[string]any)
	if ack["code"] != "pressed" || timings["api_to_pi_ms"] != float64(110) || timings["pi_handling_ms"] != float64(402) {
		t.Fatalf("ack %v timings %v", ack, timings)
	}
}

func TestCommandResultBeforeAck(t *testing.T) {
	h, _, _ := newHandler()
	call(t, h, postCommand(goodToken, `{"intent":"open"}`))
	req := request("GET", "/doors/{door}/commands/{id}", goodToken, "")
	req.PathParameters["id"] = "c-test-1"
	_, body, _ := call(t, h, req)
	if body["ack"] != nil {
		t.Fatalf("ack %v, want null before the Pi replies", body["ack"])
	}
}

func TestUnknownCommandIs404(t *testing.T) {
	h, _, _ := newHandler()
	for _, id := range []string{"c-nope", "bad/id", strings.Repeat("x", 65)} {
		req := request("GET", "/doors/{door}/commands/{id}", goodToken, "")
		req.PathParameters["id"] = id
		if status, _, _ := call(t, h, req); status != 404 {
			t.Fatalf("%q: got %d, want 404", id, status)
		}
	}
}

func TestNewCommandIDFollowsThePisRule(t *testing.T) {
	a, b := NewCommandID(t0), NewCommandID(t0)
	if !piIDRule.MatchString(a) || a == b {
		t.Fatalf("ids %q %q", a, b)
	}
}
