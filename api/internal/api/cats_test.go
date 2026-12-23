package api

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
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

func (f *fakeStore) ClaimCatPush(_ context.Context, _ string, now time.Time, cooldown time.Duration) (bool, error) {
	p := f.p()
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.catPush.IsZero() && now.Sub(p.catPush) < cooldown {
		return false, nil
	}
	p.catPush = now
	return true, nil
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

const adminPhone = "https://web.push.apple.com/me"

func catAlerter(t *testing.T) (*Alerter, *fakeStore, *fakePusher, *fakeSaver, *time.Time) {
	t.Helper()
	_, store, push := pushHandler(t)
	now := t0
	for sub, endpoint := range map[string]string{"sub-me": adminPhone, "sub-mom": "https://fcm.googleapis.com/mom"} {
		must(t, store.PutPushSub(t.Context(), PushSub{Person: sub, ID: sub, Endpoint: endpoint, P256dh: "p", Auth: "a"}))
	}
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

func TestACatIsOneNotificationToAdmins(t *testing.T) {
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
	off := false
	_, _, _ = store.UpdateSettings(t.Context(), "1", SettingsChange{CatAlerts: &off}, "Safwan", t0)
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

func TestCatSettings(t *testing.T) {
	h, store, door, _ := peopleHandler()
	h.LanRPID = lanRP
	put := func(body string) (int, map[string]any) {
		status, out, _ := call(t, h, request("PUT", "/doors/{door}/settings", "jwt-admin:sub-me", body))
		return status, out
	}
	status, body := put(`{"cat_hours":"23:00-05:30","cat_cooldown_min":60}`)
	if status != 200 || body["cat_alerts"] != true || body["cat_hours"] != "23:00-05:30" || body["cat_cooldown_min"] != 60.0 || body["sent_to_garage"] != true {
		t.Fatalf("%d %v", status, body)
	}
	if store.adminLog[0].Detail != "cat_hours 02:00-04:00 -> 23:00-05:30; cat_cooldown_min 30 -> 60" {
		t.Errorf("audit %q", store.adminLog[0].Detail)
	}
	if len(door.retained) != 1 || !strings.Contains(string(door.retained[0].payload), `"vision":{"cats":true,"hours":"23:00-05:30"}`) {
		t.Fatalf("the garage was told %+v", door.retained)
	}
	// The Pi doesn't need to know these.
	if status, body = put(`{"cat_cooldown_min":10,"open_alert_min":60}`); status != 200 || body["sent_to_garage"] != nil || len(door.retained) != 1 {
		t.Fatalf("%d %v", status, body)
	}
	door.publishErr = errors.New("no")
	if status, body = put(`{"cat_alerts":false}`); status != 200 || body["cat_alerts"] != false || body["sent_to_garage"] != false {
		t.Fatalf("saved, not sent: %d %v", status, body)
	}
	for _, bad := range []string{
		`{"cat_hours":"2-4"}`, `{"cat_hours":"24:00-02:00"}`, `{"cat_hours":"02:00-02:00"}`, `{"cat_hours":""}`,
		`{"cat_cooldown_min":9}`, `{"cat_cooldown_min":241}`, `{"cat_alerts":"yes"}`,
	} {
		if status, body = put(bad); status != 400 {
			t.Errorf("%s: %d %v", bad, status, body)
		}
	}
}

func TestTakingAccessAwayDoesntWaitForCatSettings(t *testing.T) {
	_, store, door := lanHandler()
	_, err := PublishACL(t.Context(), noSettings{store}, door, "garage/door-1", "1", lanRP, t0)
	if err != nil || len(door.retained) != 1 || strings.Contains(string(door.retained[0].payload), "vision") {
		t.Fatalf("%v %+v", err, door.retained)
	}
}

type noSettings struct{ *fakeStore }

func (noSettings) GetSettings(context.Context, string) (Settings, error) {
	return Settings{}, errors.New("throttled")
}
