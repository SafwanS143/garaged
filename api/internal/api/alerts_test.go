package api

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestDecideAlert(t *testing.T) {
	now := t0
	at := func(d time.Duration) float64 { return unixSeconds(now.Add(-d)) }
	open := func(d time.Duration) doorReport {
		return doorReport{State: "OPEN", StateSince: at(d), ReportedAt: at(30 * time.Second), Source: "local"}
	}
	alerted := func(r doorReport, ago time.Duration) AlertState {
		return AlertState{Exists: true, StateSinceMS: sinceMS(r.StateSince), SentAtMS: now.Add(-ago).UnixMilli(), Count: 1}
	}
	stale := open(3 * time.Hour)
	stale.ReportedAt = at(12 * time.Minute)
	partial := open(2 * time.Hour)
	partial.State = "PARTIAL"
	closed := open(5 * time.Hour)
	closed.State = "CLOSED"
	long := open(91 * time.Minute)
	reopened := open(95 * time.Minute) // alerted earlier, about a different opening

	cases := []struct {
		name   string
		r      doorReport
		s      Settings
		floor  int
		last   AlertState
		action string
	}{
		{"closed", closed, DefaultSettings, 15, AlertState{}, "none"},
		{"open 89 min", open(89 * time.Minute), DefaultSettings, 15, AlertState{}, "none"},
		{"open 90 min", open(90 * time.Minute), DefaultSettings, 15, AlertState{}, "alert"},
		{"part-way 2 h", partial, DefaultSettings, 15, AlertState{}, "alert"},
		{"Pi offline", stale, DefaultSettings, 15, AlertState{}, "none"},
		{"already alerted", long, DefaultSettings, 15, alerted(long, 1*time.Minute), "none"},
		{"reminder due", long, DefaultSettings, 15, alerted(long, 60*time.Minute), "reminder"},
		{"reminder nearly due (schedule jitter)", long, DefaultSettings, 15, alerted(long, 59*time.Minute+30*time.Second), "reminder"},
		{"reminder not due", long, DefaultSettings, 15, alerted(long, 55*time.Minute), "none"},
		{"reminders off", long, Settings{OpenAlertMin: 90, OpenReminderMin: 0}, 15, alerted(long, 10*time.Hour), "none"},
		{"new opening, old alert", reopened, DefaultSettings, 15, AlertState{Exists: true, StateSinceMS: 1, SentAtMS: now.Add(-time.Minute).UnixMilli()}, "alert"},
		{"setting lowered while open", open(40 * time.Minute), Settings{OpenAlertMin: 30, OpenReminderMin: 60}, 15, AlertState{}, "alert"},
		{"test value 2 min", open(3 * time.Minute), Settings{OpenAlertMin: 2, OpenReminderMin: 60}, 2, AlertState{}, "alert"},
		{"test value left behind, floor back to 15", open(3 * time.Minute), Settings{OpenAlertMin: 2, OpenReminderMin: 60}, 15, AlertState{}, "none"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, why := decideAlert(now, tc.r, tc.s, tc.floor, tc.last, 11*time.Minute); got != tc.action {
				t.Fatalf("got %s (%s), want %s", got, why, tc.action)
			}
		})
	}
}

func TestAlertWords(t *testing.T) {
	r := doorReport{State: "OPEN", Source: "voice (Dad's iPhone)"}
	n := alertNotification("1", r, 90*time.Minute, false)
	if n.Title != "Garage has been open for 1 h 30 min" || n.Body != "Opened by Dad's iPhone, by voice. Tap to check the camera or close it." || n.Tag != "door-1-open" {
		t.Fatalf("%+v", n)
	}
	r.State, r.Source = "PARTIAL", "local"
	if n = alertNotification("1", r, 150*time.Minute, true); n.Title != "Garage is still part-way open: 2 h 30 min" || !strings.HasPrefix(n.Body, "Opened by the wall button or a remote.") {
		t.Fatalf("%+v", n)
	}
	r.Source = "something new"
	if n = alertNotification("1", r, time.Hour, false); n.Body != "Tap to check the camera or close it." {
		t.Fatalf("unknown source: %+v", n)
	}
	for d, want := range map[time.Duration]string{
		30 * time.Second: "1 min", 45 * time.Minute: "45 min", 2 * time.Hour: "2 h",
		90 * time.Minute: "1 h 30 min", 50 * time.Hour: "2 days",
	} {
		if got := durationWords(d); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
	if sourceWords("app (Mom)") != "Mom, from the app" || sourceWords("app ()") != "" || sourceWords("app (Mom") != "" ||
		sourceWords("google (Mom)") != "Mom, with Google" {
		t.Error("sourceWords")
	}
}

// -- the whole check, with fakes -------------------------------------------------------------

func alerter(t *testing.T, state string, openFor time.Duration) (*Alerter, *fakeStore, *fakePusher, *time.Time) {
	t.Helper()
	store := newFakeStore()
	store.people["sub-me"] = &Person{Sub: "sub-me", Name: "Safwan", Status: StatusActive}
	store.people["sub-mom"] = &Person{Sub: "sub-mom", Name: "Mom", Status: StatusActive}
	store.people["sub-dad"] = &Person{Sub: "sub-dad", Name: "Dad", Status: StatusRestricted}
	for _, s := range []PushSub{
		{Person: "sub-me", ID: "a", Endpoint: "https://web.push.apple.com/me"},
		{Person: "sub-mom", ID: "b", Endpoint: "https://fcm.googleapis.com/fcm/send/mom"},
		{Person: "sub-mom", ID: "c", Endpoint: "https://web.push.apple.com/mom-ipad"},
		{Person: "sub-dad", ID: "d", Endpoint: "https://web.push.apple.com/dad"},    // restricted
		{Person: "sub-gone", ID: "e", Endpoint: "https://web.push.apple.com/stray"}, // no such person
	} {
		_ = store.PutPushSub(context.Background(), s)
	}
	now := t0
	since := unixSeconds(now.Add(-openFor))
	door := &fakeDoor{}
	push := newFakePusher()
	a := &Alerter{
		Door: "1", StaleAfter: 11 * time.Minute, AlertFloorMin: 15,
		Store: store, DoorLink: door, Push: push,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: func() time.Time {
			// The Pi re-reports every 5 minutes, so the report is always fresh.
			door.shadow = []byte(fmt.Sprintf(`{"state":{"reported":{"state":%q,"state_since":%f,"source":"local","reported_at":%f}}}`,
				state, since, unixSeconds(now.Add(-20*time.Second))))
			return now
		},
	}
	return a, store, push, &now
}

func TestCheckAlertsActivePeopleOnceThenReminds(t *testing.T) {
	a, store, push, now := alerter(t, "OPEN", 91*time.Minute)
	res, err := a.Check(context.Background())
	if err != nil || res.Action != "alert" || res.Sent != 3 {
		t.Fatalf("first run: %+v %v", res, err)
	}
	if _, ok := push.sent["https://web.push.apple.com/dad"]; ok {
		t.Fatal("a restricted person got the alert")
	}
	if _, ok := push.sent["https://web.push.apple.com/stray"]; ok {
		t.Fatal("a subscription with no person got the alert")
	}
	if got := push.sent["https://web.push.apple.com/me"].Title; got != "Garage has been open for 1 h 31 min" {
		t.Fatalf("title %q", got)
	}

	// Five minutes later: nothing new.
	push.sent = map[string]Notification{}
	*now = now.Add(5 * time.Minute)
	if res, _ = a.Check(context.Background()); res.Action != "none" || len(push.sent) != 0 {
		t.Fatalf("second run: %+v", res)
	}
	// An hour after the alert: a reminder.
	*now = t0.Add(60 * time.Minute)
	if res, _ = a.Check(context.Background()); res.Action != "reminder" || res.Sent != 3 {
		t.Fatalf("reminder run: %+v", res)
	}
	if got := push.sent["https://web.push.apple.com/me"].Title; got != "Garage is still open: 2 h 31 min" {
		t.Fatalf("reminder title %q", got)
	}
	if st := store.p().alert; st.Count != 2 {
		t.Fatalf("alert state %+v", st)
	}
}

func TestCheckReadsSettingsFresh(t *testing.T) {
	a, store, _, _ := alerter(t, "OPEN", 40*time.Minute)
	if res, _ := a.Check(context.Background()); res.Action != "none" {
		t.Fatalf("at 90 min: %+v", res)
	}
	thirty := 30
	_, _, _ = store.UpdateSettings(context.Background(), "1", SettingsChange{OpenAlertMin: &thirty}, "Safwan", t0)
	if res, _ := a.Check(context.Background()); res.Action != "alert" {
		t.Fatalf("after lowering to 30 min: %+v", res)
	}
}

func TestCheckLosingTheClaimSendsNothing(t *testing.T) {
	a, store, push, _ := alerter(t, "OPEN", 2*time.Hour)
	// Another run claimed this opening between our read and our write.
	a.Store = &racingStore{fakeStore: store}
	res, err := a.Check(context.Background())
	if err != nil || res.Action != "none" || len(push.sent) != 0 {
		t.Fatalf("%+v %v, sent %d", res, err, len(push.sent))
	}
}

type racingStore struct{ *fakeStore }

func (r *racingStore) ClaimAlert(context.Context, string, AlertState, AlertState) (bool, error) {
	return false, nil
}

func TestCheckQuietCases(t *testing.T) {
	for name, tc := range map[string]struct {
		state   string
		openFor time.Duration
		shadow  string
	}{
		"closed":     {"CLOSED", 5 * time.Hour, ""},
		"moving":     {"CLOSING", 5 * time.Hour, ""},
		"no shadow":  {"", 0, "-"},
		"empty":      {"", 0, `{"state":{}}`},
		"Pi offline": {"OPEN", 5 * time.Hour, `{"state":{"reported":{"state":"OPEN","state_since":1,"reported_at":2}}}`},
	} {
		t.Run(name, func(t *testing.T) {
			a, store, push, _ := alerter(t, tc.state, tc.openFor)
			door := a.DoorLink.(*fakeDoor)
			fresh := a.Now
			a.Now = func() time.Time {
				now := fresh()
				switch tc.shadow {
				case "":
				case "-":
					door.shadow, door.shadowErr = nil, ErrNoShadow
				default:
					door.shadow = []byte(tc.shadow)
				}
				return now
			}
			res, err := a.Check(context.Background())
			if err != nil || res.Action != "none" || len(push.sent) != 0 || store.p().claims != 0 {
				t.Fatalf("%+v %v", res, err)
			}
		})
	}
}

func TestCheckDeletesGoneSubscriptions(t *testing.T) {
	a, store, push, _ := alerter(t, "OPEN", 2*time.Hour)
	push.answer["https://fcm.googleapis.com/fcm/send/mom"] = &PushError{Status: 404}
	res, _ := a.Check(context.Background())
	if res.Sent != 2 || res.Gone != 1 {
		t.Fatalf("%+v", res)
	}
	subs, _ := store.ListPushSubs(context.Background(), "sub-mom")
	if len(subs) != 1 {
		t.Fatalf("mom has %d subscriptions, want 1", len(subs))
	}
}
