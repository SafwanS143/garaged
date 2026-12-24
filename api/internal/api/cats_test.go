package api

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

// -- fakes ------------------------------------------------------------------------------

func (f *fakeStore) PutCat(_ context.Context, _ string, c Cat) (bool, error) {
	p := f.p()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, have := range p.cats {
		if have.AtMS == c.AtMS {
			return false, nil
		}
	}
	p.cats = append(p.cats, c)
	return true, nil
}

func (f *fakeStore) ClaimCatPush(_ context.Context, _, sub string, now time.Time, cooldown time.Duration) (bool, error) {
	p := f.p()
	p.mu.Lock()
	defer p.mu.Unlock()
	if sub == p.catClaimFails {
		return false, errors.New("throttled")
	}
	if last, ok := p.catPush[sub]; ok && now.Sub(last) < cooldown {
		return false, nil
	}
	if p.catPush == nil {
		p.catPush = map[string]time.Time{}
	}
	p.catPush[sub] = now
	return true, nil
}

func (f *fakeStore) SetCatAlerts(_ context.Context, sub string, c CatAlertsChange, _ time.Time) (CatAlerts, CatAlerts, error) {
	p := f.people[sub]
	if p == nil || p.Status == StatusRemoved {
		return CatAlerts{}, CatAlerts{}, ErrNotFound
	}
	old := p.Cats
	p.Cats = c.Apply(old)
	return old, p.Cats, nil
}

type fakeSaver struct {
	keys []string
	err  error
}

func (s *fakeSaver) SavePhoto(_ context.Context, key string, _ []byte) error {
	if s.err != nil {
		return s.err
	}
	s.keys = append(s.keys, key)
	return nil
}

const (
	adminPhone = "https://web.push.apple.com/me"
	momPhone   = "https://fcm.googleapis.com/mom"
)

// aroundT0 is hours that include t0, in UTC (the tests' garage).
func aroundT0(before, after time.Duration) string {
	return t0.Add(-before).UTC().Format("15:04") + "-" + t0.Add(after).UTC().Format("15:04")
}

func catAlerter(t *testing.T) (*Alerter, *fakeStore, *fakePusher, *fakeSaver, *time.Time) {
	t.Helper()
	_, store, push := pushHandler(t)
	now := t0
	for sub, endpoint := range map[string]string{"sub-me": adminPhone, "sub-mom": momPhone} {
		must(t, store.PutPushSub(t.Context(), PushSub{Person: sub, ID: sub, Endpoint: endpoint, P256dh: "p", Auth: "a"}))
	}
	store.people["sub-me"].Cats = CatAlerts{On: true, Hours: aroundT0(12*time.Hour, 11*time.Hour), CooldownMin: 30}
	saver := &fakeSaver{}
	return &Alerter{
		Door: "1", Store: store, Push: push, Photos: saver, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: func() time.Time { return now },
	}, store, push, saver, &now
}

func catMessage(at time.Time, change ...string) []byte {
	jpeg := base64.StdEncoding.EncodeToString([]byte("\xff\xd8\xff\xe0 cat"))
	m := fmt.Sprintf(`{"type":"detection","id":"d-%d","at":%f,"kind":"cat","score":0.81,"model":"yolo26s-coco-640","jpeg":"%s"}`,
		at.UnixMilli(), unixSeconds(at), jpeg)
	return []byte(strings.NewReplacer(change...).Replace(m))
}

// -- one visit, one notification ------------------------------------------------------------

func TestACatIsOneNotificationToWhoeverWantsIt(t *testing.T) {
	a, store, push, saver, now := catAlerter(t)
	ctx := t.Context()
	seen := now.Add(-3 * time.Second)
	res, err := a.HandleDetection(ctx, catMessage(seen))
	if err != nil || res.Action != "push" || res.Sent != 1 || !res.Photo {
		t.Fatalf("%+v %v", res, err)
	}
	id := catID(seen.UnixMilli())
	same(t, "notification", push.sent, map[string]Notification{adminPhone: {
		Title: "Cat in the garage", Body: "Tap to see the photo.", Tag: "door-1-cat", URL: "/#/activity?cat=" + id,
	}})
	same(t, "photo", saver.keys, []string{"door-1/" + id + ".jpg"})

	// The same message again, then another cat inside the cooldown: silence,
	// but the second visit is in the log.
	push.sent = map[string]Notification{}
	if res, err = a.HandleDetection(ctx, catMessage(seen)); err != nil || res.Action != "duplicate" {
		t.Fatalf("%+v %v", res, err)
	}
	*now = now.Add(29 * time.Minute)
	if res, err = a.HandleDetection(ctx, catMessage(*now)); err != nil || res.Action != "cooldown" {
		t.Fatalf("%+v %v", res, err)
	}
	if len(push.sent) != 0 || len(store.p().cats) != 2 {
		t.Fatalf("pushed %v, logged %v", push.sent, store.p().cats)
	}
	*now = now.Add(2 * time.Minute)
	if res, err = a.HandleDetection(ctx, catMessage(*now)); err != nil || res.Action != "push" {
		t.Fatalf("after the cooldown: %+v %v", res, err)
	}
}

func TestALateCat(t *testing.T) {
	a, store, push, _, now := catAlerter(t)
	if res, err := a.HandleDetection(t.Context(), catMessage(now.Add(-5*time.Hour))); err != nil || res.Action != "old" || len(push.sent) != 0 {
		t.Fatalf("seen during an outage: %+v %v", res, err)
	}
	if len(store.p().cats) != 1 {
		t.Fatal("not in the log")
	}
	if _, err := a.HandleDetection(t.Context(), catMessage(now.Add(-12*time.Minute))); err != nil || push.sent[adminPhone].Body != "Seen 12 min ago. Tap to see the photo." {
		t.Fatalf("%v %v", push.sent, err)
	}
}

func TestACatWithoutItsPhotoStillCounts(t *testing.T) {
	a, store, push, saver, now := catAlerter(t)
	saver.err = errors.New("S3 is down")
	res, err := a.HandleDetection(t.Context(), catMessage(*now))
	if err != nil || res.Action != "push" || res.Photo || store.p().cats[0].Photo {
		t.Fatalf("%+v %v", res, err)
	}
	if n := push.sent[adminPhone]; n.URL != "/#/" || !strings.Contains(n.Body, "couldn't be saved") {
		t.Fatalf("%+v", n)
	}
}

func TestCatAlertsOffKeepNothing(t *testing.T) {
	a, store, push, saver, now := catAlerter(t)
	store.people["sub-me"].Cats.On = false
	if res, err := a.HandleDetection(t.Context(), catMessage(*now)); err != nil || res.Action != "off" {
		t.Fatalf("%+v %v", res, err)
	}
	if len(saver.keys)+len(store.p().cats)+len(push.sent) != 0 {
		t.Fatal("something was kept")
	}
}

func TestBadDetectionsAreRefused(t *testing.T) {
	id := fmt.Sprintf("d-%d", t0.UnixMilli())
	for name, change := range map[string][]string{
		"path in the id":  {id, "../../x"},
		"a person":        {`"cat"`, `"person"`},
		"score":           {"0.81", "81"},
		"model":           {"yolo26s-coco-640", "<b>"},
		"not a photo":     {`"jpeg":"`, `"jpeg":"AAAA`},
		"not base64":      {`"jpeg":"`, `"jpeg":"*`},
		"photo too big":   {`"jpeg":"`, `"jpeg":"` + strings.Repeat("/9j/", 40_000)},
		"last week":       {id, fmt.Sprintf("d-%d", t0.Add(-7*24*time.Hour).UnixMilli())},
		"tomorrow":        {id, fmt.Sprintf("d-%d", t0.Add(24*time.Hour).UnixMilli())},
		"not even an obj": {"{", "["},
	} {
		t.Run(name, func(t *testing.T) {
			a, store, push, saver, _ := catAlerter(t)
			_, err := a.HandleDetection(t.Context(), catMessage(t0, change...))
			if err == nil || len(saver.keys)+len(store.p().cats)+len(push.sent) != 0 {
				t.Fatalf("err %v", err)
			}
			if len(err.Error()) > 80 {
				t.Fatalf("the error quotes the message: %v", err)
			}
		})
	}
}

func TestOnlyTheRulesEventsAreDetections(t *testing.T) {
	schedule := `{"version":"0","id":"d-1","detail-type":"Scheduled Event","source":"aws.scheduler","detail":"{}"}`
	for raw, want := range map[string]bool{schedule: false, `{}`: false, `null`: false, `"x"`: false, string(catMessage(t0)): true} {
		if IsDetection([]byte(raw)) != want {
			t.Errorf("%.60s", raw)
		}
	}
}

// -- the app's side ---------------------------------------------------------------------------

func TestCatPhotoLink(t *testing.T) {
	h, _, _, _ := peopleHandler()
	get := func(token, id string) (int, map[string]any) {
		req := request("GET", "/doors/{door}/detections/{id}/photo", token, "")
		req.PathParameters["id"] = id
		status, body, _ := call(t, h, req)
		return status, body
	}
	id := catID(t0.Add(-6 * 24 * time.Hour).UnixMilli())
	status, body := get("jwt:sub-mom", id)
	if status != 200 || !strings.Contains(body["url"].(string), "/door-1/"+id+".jpg?") {
		t.Fatalf("%d %v", status, body)
	}
	for name, tc := range map[string]struct {
		token, id string
		want      int
	}{
		"a voice key":         {goodToken, id, 403},
		"nobody":              {"", id, 401},
		"deleted by now":      {"jwt:sub-mom", catID(t0.Add(-8 * 24 * time.Hour).UnixMilli()), 404},
		"a snapshot's id":     {"jwt:sub-mom", "s-1798000000000-ab", 404},
		"out of the folder":   {"jwt:sub-mom", "d-1798000000000/../x", 404},
		"something after it":  {"jwt:sub-mom", id + "\n", 404},
		"not an id whatsover": {"jwt:sub-mom", "", 404},
	} {
		if status, body := get(tc.token, tc.id); status != tc.want {
			t.Errorf("%s: %d %v", name, status, body)
		}
	}
}

func TestOldCatsKeepTheirRowNotTheirPhoto(t *testing.T) {
	h, store, _, _ := peopleHandler()
	now := unixSeconds(t0)
	store.events = []Event{{At: now - 60, Kind: "cat", Photo: "d-new"}, {At: now - 8*86400, Kind: "cat", Photo: "d-old"}}
	_, body, _ := call(t, h, request("GET", "/doors/{door}/events", "jwt:sub-mom", ""))
	evs := body["events"].([]any)
	if len(evs) != 2 || evs[0].(map[string]any)["photo"] != "d-new" || evs[1].(map[string]any)["photo"] != nil {
		t.Fatalf("%v", evs)
	}
}

func TestEveryoneHasTheirOwnCatAlerts(t *testing.T) {
	h, store, door, _ := peopleHandler()
	h.LanRPID = lanRP
	for _, p := range store.people {
		p.Cats = DefaultCatAlerts // as read from the database
	}
	put := func(token, body string) (int, map[string]any) {
		status, out, _ := call(t, h, request("PUT", "/me/cat-alerts", token, body))
		return status, out
	}
	mine := func(token string) map[string]any {
		_, me, _ := call(t, h, request("GET", "/me", token, ""))
		return me["cats"].(map[string]any)
	}
	const mom, admin = "jwt:sub-mom", "jwt-admin:sub-me"
	limits := map[string]any{"cooldown_min": map[string]any{"min": 10.0, "max": 240.0}}
	off := map[string]any{"on": false, "hours": "02:00-04:00", "cooldown_min": 30.0, "limits": limits}
	same(t, "off at first, for admins too", []map[string]any{mine(mom), mine(admin)}, []map[string]any{off, off})

	// Family can, without an admin.
	status, body := put(mom, `{"on":true,"hours":"23:00-05:30","cooldown_min":60}`)
	want := map[string]any{"on": true, "hours": "23:00-05:30", "cooldown_min": 60.0, "limits": limits}
	same(t, "mom's", mine(mom), want)
	want["sent_to_garage"] = true
	if status != 200 {
		t.Fatalf("%d %v", status, body)
	}
	same(t, "the answer", body, want)
	same(t, "the admin's are untouched", mine(admin), off)
	if rec := store.adminLog[0]; rec.Action != "cat_alerts.update" || rec.Actor != "Mom" || rec.Target != "sub-mom" ||
		rec.Detail != "on false -> true; hours 02:00-04:00 -> 23:00-05:30; cooldown_min 30 -> 60" {
		t.Errorf("audit %+v", rec)
	}
	same(t, "the garage watches", lastACL(t, door).Vision.Hours, []string{"23:00-05:30"})
	if strings.Contains(string(door.retained[0].payload), "Mom") {
		t.Error("the garage doesn't need to know whose hours they are")
	}

	put(admin, `{"on":true}`)
	same(t, "both", lastACL(t, door).Vision.Hours, []string{"02:00-04:00", "23:00-05:30"})
	put(admin, `{"hours":"23:00-05:30"}`)
	same(t, "the same twice", lastACL(t, door).Vision.Hours, []string{"23:00-05:30"})

	// Taking someone's access away takes their hours with it.
	put(admin, `{"hours":"01:00-02:00"}`)
	_, _, _ = call(t, h, personActionRequest("sub-mom", "restrict"))
	same(t, "mom restricted", lastACL(t, door).Vision.Hours, []string{"01:00-02:00"})
	if status, _ = put(mom, `{"on":false}`); status != 403 {
		t.Errorf("restricted: %d", status)
	}

	// The Pi doesn't need to know this one.
	sent := len(door.retained)
	if status, body = put(admin, `{"cooldown_min":10}`); status != 200 || body["sent_to_garage"] != nil || len(door.retained) != sent {
		t.Errorf("%d %v", status, body)
	}
	door.publishErr = errors.New("no")
	if status, body = put(admin, `{"on":false}`); status != 200 || body["on"] != false || body["sent_to_garage"] != false {
		t.Errorf("saved, not sent: %d %v", status, body)
	}
	for _, bad := range []string{
		`{}`, `{"hours":"2-4"}`, `{"hours":"24:00-02:00"}`, `{"hours":"02:00-02:00"}`, `{"hours":""}`,
		`{"cooldown_min":9}`, `{"cooldown_min":241}`, `{"on":"yes"}`, `{"on":true,"sub":"sub-mom"}`,
	} {
		if status, body = put(admin, bad); status != 400 {
			t.Errorf("%s: %d %v", bad, status, body)
		}
	}
	if status, _ = put(goodToken, `{"on":true}`); status != 403 {
		t.Errorf("a voice key: %d", status)
	}
}

func personActionRequest(id, action string) events.APIGatewayV2HTTPRequest {
	req := request("POST", "/admin/people/{id}/{action}", "jwt-admin:sub-me", "")
	req.PathParameters["id"], req.PathParameters["action"] = id, action
	return req
}

func TestCatsGoToThoseWhoseHoursItIs(t *testing.T) {
	now, later := aroundT0(time.Hour, time.Hour), aroundT0(-time.Hour, 2*time.Hour)
	for name, tc := range map[string]struct {
		me, mom CatAlerts
		change  func(*fakeStore)
		action  string
		phones  []string
	}{
		"both":            {CatAlerts{true, now, 30}, CatAlerts{true, now, 30}, nil, "push", []string{momPhone, adminPhone}},
		"only mom":        {CatAlerts{false, now, 30}, CatAlerts{true, now, 30}, nil, "push", []string{momPhone}},
		"my hours later":  {CatAlerts{true, later, 30}, CatAlerts{true, now, 30}, nil, "push", []string{momPhone}},
		"nobody's hours":  {CatAlerts{true, later, 30}, CatAlerts{true, later, 30}, nil, "off", nil},
		"mom restricted":  {CatAlerts{true, now, 30}, CatAlerts{true, now, 30}, func(s *fakeStore) { s.people["sub-mom"].Status = StatusRestricted }, "push", []string{adminPhone}},
		"no phone":        {CatAlerts{}, CatAlerts{true, now, 30}, func(s *fakeStore) { _ = s.DeletePushSub(context.Background(), "sub-mom", "sub-mom") }, "no_phones", nil},
		"one claim fails": {CatAlerts{true, now, 30}, CatAlerts{true, now, 30}, func(s *fakeStore) { s.p().catClaimFails = "sub-mom" }, "push", []string{adminPhone}},
	} {
		t.Run(name, func(t *testing.T) {
			a, store, push, _, _ := catAlerter(t)
			store.people["sub-me"].Cats, store.people["sub-mom"].Cats = tc.me, tc.mom
			if tc.change != nil {
				tc.change(store)
			}
			res, err := a.HandleDetection(t.Context(), catMessage(t0))
			if (err != nil) != (name == "one claim fails") {
				t.Errorf("error %v", err)
			}
			if got := slices.Sorted(maps.Keys(push.sent)); res.Action != tc.action || !slices.Equal(got, tc.phones) {
				t.Errorf("%+v, to %v", res, got)
			}
		})
	}
}

func TestEachPersonHasTheirOwnCooldown(t *testing.T) {
	a, store, push, _, now := catAlerter(t)
	store.people["sub-mom"].Cats = CatAlerts{On: true, Hours: aroundT0(time.Hour, time.Hour), CooldownMin: 10}
	var got [][]string
	for range 3 { // now, 15 and 30 minutes later: mine is 30, hers 10
		push.sent = map[string]Notification{}
		if _, err := a.HandleDetection(t.Context(), catMessage(*now)); err != nil {
			t.Fatal(err)
		}
		got = append(got, slices.Sorted(maps.Keys(push.sent)))
		*now = now.Add(15 * time.Minute)
	}
	same(t, "told", got, [][]string{{momPhone, adminPhone}, {momPhone}, {momPhone, adminPhone}})
}

func TestCatHoursAreGarageTime(t *testing.T) {
	toronto, err := time.LoadLocation("America/Toronto")
	must(t, err)
	at := func(hours, utc string) bool {
		when, err := time.Parse(time.RFC3339, utc)
		must(t, err)
		return CatAlerts{Hours: hours}.at(when.In(toronto))
	}
	for _, tc := range []struct {
		hours, utc string
		want       bool
	}{
		{"02:00-04:00", "2026-12-24T07:00:00Z", true}, // 02:00 in winter
		{"02:00-04:00", "2026-12-24T06:59:59Z", false},
		{"02:00-04:00", "2026-12-24T08:59:59Z", true},
		{"02:00-04:00", "2026-12-24T09:00:00Z", false},
		{"02:00-04:00", "2027-07-01T06:00:00Z", true}, // and in summer
		{"22:30-06:00", "2026-12-24T03:30:00Z", true},
		{"22:30-06:00", "2026-12-24T10:59:00Z", true},
		{"22:30-06:00", "2026-12-24T11:00:00Z", false},
	} {
		if at(tc.hours, tc.utc) != tc.want {
			t.Errorf("%s at %s", tc.hours, tc.utc)
		}
	}
}
