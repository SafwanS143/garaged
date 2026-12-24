package api

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

// -- fake store: settings, push subscriptions, alert state ---------------------------------

type pushFakes struct {
	mu            sync.Mutex
	settings      map[string]Settings
	subs          map[string]PushSub // person + "/" + id
	alert         AlertState
	claims        int
	presence      Presence
	link          LinkState
	cats          []Cat
	catPush       map[string]time.Time
	catClaimFails string // this person's claim errors
}

var fakesByStore sync.Map // *fakeStore -> *pushFakes, so newFakeStore needn't change

func (f *fakeStore) p() *pushFakes {
	v, _ := fakesByStore.LoadOrStore(f, &pushFakes{settings: map[string]Settings{}, subs: map[string]PushSub{}})
	return v.(*pushFakes)
}

func (f *fakeStore) GetSettings(_ context.Context, door string) (Settings, error) {
	if f.failAll != nil {
		return Settings{}, f.failAll
	}
	p := f.p()
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := p.settings[door]; ok {
		return s, nil
	}
	return DefaultSettings, nil
}

func (f *fakeStore) UpdateSettings(ctx context.Context, door string, c SettingsChange, by string, at time.Time) (Settings, Settings, error) {
	old, _ := f.GetSettings(ctx, door)
	cur := c.Apply(old)
	cur.UpdatedBy, cur.UpdatedAt = by, at.UTC().Format(time.RFC3339)
	p := f.p()
	p.mu.Lock()
	p.settings[door] = cur
	p.mu.Unlock()
	return old, cur, nil
}

func (f *fakeStore) PutPushSub(_ context.Context, s PushSub) error {
	p := f.p()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.subs[s.Person+"/"+s.ID] = s
	return nil
}

func (f *fakeStore) DeletePushSub(_ context.Context, person, id string) error {
	p := f.p()
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.subs, person+"/"+id)
	return nil
}

func (f *fakeStore) ListPushSubs(_ context.Context, person string) ([]PushSub, error) {
	p := f.p()
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []PushSub
	for _, s := range p.subs {
		if person == "" || s.Person == person {
			out = append(out, s)
		}
	}
	return out, nil
}

func (f *fakeStore) GetAlertState(context.Context, string) (AlertState, error) {
	p := f.p()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.alert, nil
}

func (f *fakeStore) ClaimAlert(_ context.Context, _ string, prev, next AlertState) (bool, error) {
	p := f.p()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.alert != prev {
		return false, nil
	}
	p.alert = next
	p.claims++
	return true, nil
}

func (f *fakeStore) GetPresence(context.Context, string) (Presence, error) {
	p := f.p()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.presence, nil
}

func (f *fakeStore) GetLinkState(context.Context, string) (LinkState, error) {
	p := f.p()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.link, nil
}

func (f *fakeStore) ClaimLink(_ context.Context, _ string, prev, next LinkState) (bool, error) {
	p := f.p()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.link != prev {
		return false, nil
	}
	p.link = next
	p.claims++
	return true, nil
}

// fakePusher records what was sent, and answers per endpoint.
type fakePusher struct {
	mu     sync.Mutex
	sent   map[string]Notification // endpoint -> what it got
	answer map[string]error        // endpoint -> refusal
	keyErr error
}

func newFakePusher() *fakePusher {
	return &fakePusher{sent: map[string]Notification{}, answer: map[string]error{}}
}

func (p *fakePusher) PublicKey(context.Context) (string, error) { return "BPUBLIC", p.keyErr }

func (p *fakePusher) Send(_ context.Context, s PushSubscription, payload []byte, _ PushOptions) error {
	if err := checkPushEndpoint(s.Endpoint); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.answer[s.Endpoint]; err != nil {
		return err
	}
	var n Notification
	_ = json.Unmarshal(payload, &n)
	p.sent[s.Endpoint] = n
	return nil
}

func pushHandler(t *testing.T) (*Handler, *fakeStore, *fakePusher) {
	h, store, _, _ := peopleHandler()
	push := newFakePusher()
	h.Push = push
	return h, store, push
}

func subscribeBody(t *testing.T, endpoint string) string {
	s := newBrowser(t).sub(endpoint)
	return mustJSON(map[string]any{"endpoint": s.Endpoint, "expirationTime": nil, "keys": map[string]string{"p256dh": s.P256dh, "auth": s.Auth}})
}

// -- settings ---------------------------------------------------------------------------

func TestSettingsDefaultsAndAdminChange(t *testing.T) {
	h, store, door, _ := peopleHandler()
	status, body, _ := call(t, h, request("GET", "/doors/{door}/settings", "jwt:sub-mom", ""))
	if status != 200 || body["open_alert_min"] != float64(90) || body["open_reminder_min"] != float64(60) {
		t.Fatalf("defaults: %d %v", status, body)
	}
	limits := body["limits"].(map[string]any)["open_alert_min"].(map[string]any)
	if limits["min"] != float64(15) || limits["max"] != float64(720) {
		t.Fatalf("limits %v", limits)
	}

	status, body, _ = call(t, h, request("PUT", "/doors/{door}/settings", "jwt-admin:sub-me", `{"open_alert_min":60}`))
	if status != 200 || body["open_alert_min"] != float64(60) || body["open_reminder_min"] != float64(60) || body["updated_by"] != "Safwan" {
		t.Fatalf("put: %d %v", status, body)
	}
	if len(store.adminLog) != 1 || store.adminLog[0].Action != "settings.update" ||
		store.adminLog[0].Detail != "open_alert_min 90 -> 60" || store.adminLog[0].Actor != "Safwan" {
		t.Fatalf("audit %+v", store.adminLog)
	}
	// Family sees the new value.
	if _, body, _ = call(t, h, request("GET", "/doors/{door}/settings", "jwt:sub-mom", "")); body["open_alert_min"] != float64(60) {
		t.Fatalf("family read %v", body)
	}
	// The same value again changes nothing and isn't audited.
	call(t, h, request("PUT", "/doors/{door}/settings", "jwt-admin:sub-me", `{"open_alert_min":60}`))
	if len(store.adminLog) != 1 {
		t.Fatalf("a no-op was audited: %+v", store.adminLog)
	}
	// Settings never move the door.
	if len(door.sent) != 0 {
		t.Fatal("published something")
	}
}

func TestSettingsRefusals(t *testing.T) {
	cases := []struct {
		name, method, token, body string
		want                      int
	}{
		{"family can't change", "PUT", "jwt:sub-mom", `{"open_alert_min":60}`, 403},
		{"voice key can't change", "PUT", goodToken, `{"open_alert_min":60}`, 403},
		{"voice key can't read", "GET", goodToken, ``, 403},
		{"no token", "PUT", "", `{"open_alert_min":60}`, 401},
		{"below 15", "PUT", "jwt-admin:sub-me", `{"open_alert_min":14}`, 400},
		{"over 12 h", "PUT", "jwt-admin:sub-me", `{"open_alert_min":721}`, 400},
		{"reminder 10", "PUT", "jwt-admin:sub-me", `{"open_reminder_min":10}`, 400},
		{"reminder 241", "PUT", "jwt-admin:sub-me", `{"open_reminder_min":241}`, 400},
		{"half minutes", "PUT", "jwt-admin:sub-me", `{"open_alert_min":90.5}`, 400},
		{"a string", "PUT", "jwt-admin:sub-me", `{"open_alert_min":"90"}`, 400},
		{"unknown field", "PUT", "jwt-admin:sub-me", `{"open_alert_min":90,"door":"2"}`, 400},
		{"nothing to change", "PUT", "jwt-admin:sub-me", `{}`, 400},
		{"two objects", "PUT", "jwt-admin:sub-me", `{"open_alert_min":90}{}`, 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, store, _, _ := peopleHandler()
			status, body, _ := call(t, h, request(tc.method, "/doors/{door}/settings", tc.token, tc.body))
			if status != tc.want {
				t.Fatalf("got %d %v, want %d", status, body, tc.want)
			}
			if s, _ := store.GetSettings(context.Background(), "1"); s != DefaultSettings {
				t.Fatalf("settings changed to %+v", s)
			}
			if len(store.adminLog) != 0 {
				t.Fatal("refusal was audited as a change")
			}
		})
	}
}

func TestSettingsReminderOffAndFloor(t *testing.T) {
	h, _, _, _ := peopleHandler()
	if status, body, _ := call(t, h, request("PUT", "/doors/{door}/settings", "jwt-admin:sub-me", `{"open_reminder_min":0}`)); status != 200 || body["open_reminder_min"] != float64(0) {
		t.Fatalf("reminders off: %d %v", status, body)
	}
	// With the floor lowered for the done-when test, 2 is allowed.
	if status, _, _ := call(t, h, request("PUT", "/doors/{door}/settings", "jwt-admin:sub-me", `{"open_alert_min":2}`)); status != 400 {
		t.Fatalf("2 allowed at the normal floor: %d", status)
	}
	h.Cfg.AlertFloorMin = 2
	status, body, _ := call(t, h, request("PUT", "/doors/{door}/settings", "jwt-admin:sub-me", `{"open_alert_min":2}`))
	if status != 200 || body["limits"].(map[string]any)["open_alert_min"].(map[string]any)["min"] != float64(2) {
		t.Fatalf("lowered floor: %d %v", status, body)
	}
}

// -- push subscriptions --------------------------------------------------------------------

func TestSubscribeTestAndUnsubscribe(t *testing.T) {
	h, store, push := pushHandler(t)
	_, body, _ := call(t, h, request("GET", "/push/key", "jwt:sub-mom", ""))
	if body["public_key"] != "BPUBLIC" {
		t.Fatalf("key %v", body)
	}

	ep := "https://web.push.apple.com/QGuQyavXutnMSbyRxCNKSv"
	req := request("POST", "/push/subscriptions", "jwt:sub-mom", subscribeBody(t, ep))
	req.Headers["user-agent"] = "Mozilla/5.0 (iPhone; CPU iPhone OS 26_1 like Mac OS X)"
	status, body, _ := call(t, h, req)
	if status != 201 || body["id"] != SubscriptionID(ep) || body["device"] != "iPhone" {
		t.Fatalf("subscribe: %d %v", status, body)
	}
	// Again (the app re-sends on start): still one.
	call(t, h, request("POST", "/push/subscriptions", "jwt:sub-mom", subscribeBody(t, ep)))
	if subs, _ := store.ListPushSubs(context.Background(), "sub-mom"); len(subs) != 1 {
		t.Fatalf("%d subs", len(subs))
	}

	status, body, _ = call(t, h, request("POST", "/push/test", "jwt:sub-mom", ""))
	if status != 200 || body["sent"] != float64(1) || push.sent[ep].Title != "Notifications are on" {
		t.Fatalf("test: %d %v %v", status, body, push.sent)
	}

	// Someone else can't remove Mom's phone: the delete is scoped to the caller.
	call(t, h, withPath(request("DELETE", "/push/subscriptions/{id}", "jwt-admin:sub-me", ""), SubscriptionID(ep), ""))
	if subs, _ := store.ListPushSubs(context.Background(), "sub-mom"); len(subs) != 1 {
		t.Fatal("another person removed Mom's subscription")
	}
	status, _, _ = call(t, h, withPath(request("DELETE", "/push/subscriptions/{id}", "jwt:sub-mom", ""), SubscriptionID(ep), ""))
	if subs, _ := store.ListPushSubs(context.Background(), "sub-mom"); status != 200 || len(subs) != 0 {
		t.Fatalf("unsubscribe: %d, %d left", status, len(subs))
	}
	if status, body, _ = call(t, h, request("POST", "/push/test", "jwt:sub-mom", "")); status != 409 {
		t.Fatalf("test with no phones: %d %v", status, body)
	}
}

func TestSubscribeRefusals(t *testing.T) {
	h, store, _ := pushHandler(t)
	for name, tc := range map[string]struct {
		token, body string
		want        int
	}{
		"voice key":        {goodToken, subscribeBody(t, "https://fcm.googleapis.com/fcm/send/a"), 403},
		"not a push host":  {"jwt:sub-mom", subscribeBody(t, "https://example.com/push"), 400},
		"metadata service": {"jwt:sub-mom", subscribeBody(t, "https://169.254.169.254/x"), 400},
		"plain http":       {"jwt:sub-mom", subscribeBody(t, "http://fcm.googleapis.com/fcm/send/a"), 400},
		"bad keys":         {"jwt:sub-mom", `{"endpoint":"https://fcm.googleapis.com/fcm/send/a","keys":{"p256dh":"AAAA","auth":"AAAA"}}`, 400},
		"not json":         {"jwt:sub-mom", `nope`, 400},
	} {
		if status, body, _ := call(t, h, request("POST", "/push/subscriptions", tc.token, tc.body)); status != tc.want {
			t.Errorf("%s: got %d %v, want %d", name, status, body, tc.want)
		}
	}
	if subs, _ := store.ListPushSubs(context.Background(), ""); len(subs) != 0 {
		t.Fatalf("stored %d", len(subs))
	}
	if status, _, _ := call(t, h, withPath(request("DELETE", "/push/subscriptions/{id}", "jwt:sub-mom", ""), "../x", "")); status != 404 {
		t.Fatalf("bad id: %d", status)
	}
}

func TestSubscribeCapsPhonesPerPerson(t *testing.T) {
	h, _, _ := pushHandler(t)
	for i := range maxPushSubsPerPerson {
		ep := "https://fcm.googleapis.com/fcm/send/" + strings.Repeat("a", i+1)
		if status, _, _ := call(t, h, request("POST", "/push/subscriptions", "jwt:sub-mom", subscribeBody(t, ep))); status != 201 {
			t.Fatalf("phone %d: %d", i, status)
		}
	}
	if status, _, _ := call(t, h, request("POST", "/push/subscriptions", "jwt:sub-mom", subscribeBody(t, "https://fcm.googleapis.com/fcm/send/z"))); status != 409 {
		t.Fatalf("over the cap: %d", status)
	}
	// Refreshing one already there still works at the cap.
	if status, _, _ := call(t, h, request("POST", "/push/subscriptions", "jwt:sub-mom", subscribeBody(t, "https://fcm.googleapis.com/fcm/send/a"))); status != 201 {
		t.Fatalf("refresh at cap: %d", status)
	}
}

func TestPushOffWithoutSender(t *testing.T) {
	h, _, _, _ := peopleHandler()
	if status, _, _ := call(t, h, request("GET", "/push/key", "jwt:sub-mom", "")); status != 503 {
		t.Fatalf("got %d", status)
	}
}

func TestGoneSubscriptionsAreDeleted(t *testing.T) {
	h, store, push := pushHandler(t)
	keep, gone, flaky := "https://fcm.googleapis.com/fcm/send/keep", "https://fcm.googleapis.com/fcm/send/gone", "https://web.push.apple.com/flaky"
	for _, ep := range []string{keep, gone, flaky} {
		call(t, h, request("POST", "/push/subscriptions", "jwt:sub-mom", subscribeBody(t, ep)))
	}
	push.answer[gone] = &PushError{Status: 410}
	push.answer[flaky] = &PushError{Status: 500}
	// Just subscribed: a 410 now is FCM catching up, not a dead phone.
	_, body, _ := call(t, h, request("POST", "/push/test", "jwt:sub-mom", ""))
	if body["sent"] != float64(1) || body["removed"] != float64(0) || body["failed"] != float64(2) {
		t.Fatalf("right after subscribing: %v", body)
	}
	if subs, _ := store.ListPushSubs(context.Background(), "sub-mom"); len(subs) != 3 {
		t.Fatalf("a just-saved subscription was deleted: %d left", len(subs))
	}
	// A minute later, 410 means gone.
	h.Now = func() time.Time { return t0.Add(freshSub) }
	_, body, _ = call(t, h, request("POST", "/push/test", "jwt:sub-mom", ""))
	if body["sent"] != float64(1) || body["removed"] != float64(1) || body["failed"] != float64(1) {
		t.Fatalf("result %v", body)
	}
	subs, _ := store.ListPushSubs(context.Background(), "sub-mom")
	if len(subs) != 2 {
		t.Fatalf("want the 410 one deleted and the 500 one kept, have %d", len(subs))
	}
	for _, s := range subs {
		if s.Endpoint == gone {
			t.Fatal("410 subscription kept")
		}
	}
}
