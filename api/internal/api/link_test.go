package api

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestDecideLink(t *testing.T) {
	now := t0
	ms := func(ago time.Duration) int64 { return now.Add(-ago).UnixMilli() }
	at := func(ago time.Duration) float64 { return float64(ms(ago)) / 1000 }
	cases := []struct {
		name     string
		reported float64
		p        Presence
		offline  bool
	}{
		{"reporting, no presence yet", at(time.Minute), Presence{}, false},
		{"reporting, connected", at(time.Minute), Presence{"connected", ms(2 * time.Hour)}, false},
		{"disconnected 6 min", at(8 * time.Minute), Presence{"disconnected", ms(6 * time.Minute)}, true},
		{"disconnected 2 min", at(4 * time.Minute), Presence{"disconnected", ms(2 * time.Minute)}, false},
		{"old disconnect, reported since (out of order)", at(time.Minute), Presence{"disconnected", ms(10 * time.Minute)}, false},
		{"connected but silent past stale", at(12 * time.Minute), Presence{"connected", ms(time.Hour)}, true},
		{"no presence, silent past stale", at(12 * time.Minute), Presence{}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, _, why := decideLink(now, tc.reported, tc.p, 11*time.Minute); got != tc.offline {
				t.Fatalf("offline=%v (%s), want %v", got, why, tc.offline)
			}
		})
	}
}

// linkAlerter: an Alerter whose Pi last reported reportedAgo ago.
func linkAlerter(t *testing.T, reportedAgo time.Duration) (*Alerter, *fakeStore, *fakePusher, *time.Time, *[]map[string]float64) {
	t.Helper()
	a, store, push, now := alerter(t, "CLOSED", time.Hour)
	store.people["sub-me"].Role = RoleAdmin
	store.people["sub-mom"].Role = RoleFamily
	door := a.DoorLink.(*fakeDoor)
	var metrics []map[string]float64
	a.Metrics = func(_ time.Time, m map[string]float64) { metrics = append(metrics, m) }
	a.Now = func() time.Time {
		door.shadow = []byte(fmt.Sprintf(`{"state":{"reported":{"state":"CLOSED","state_since":1,"reported_at":%f,
			"health":{"cpu_c":31.5,"wifi_dbm":-48,"wifi_drops_24h":2,"mqtt_connects":3}}}}`,
			unixSeconds(t0.Add(-reportedAgo))))
		return *now
	}
	return a, store, push, now, &metrics
}

func TestLinkOfflineThenBackOnlinePushesAdminsOnce(t *testing.T) {
	a, store, push, now, metrics := linkAlerter(t, 30*time.Second)
	ctx := context.Background()

	// Online: nothing to say, but the health metrics go out.
	res, err := a.CheckLink(ctx)
	if err != nil || !res.Online || res.Action != "none" || len(push.sent) != 0 {
		t.Fatalf("online: %+v %v", res, err)
	}
	if m := (*metrics)[0]; m["PiOnline"] != 1 || m["CpuTempC"] != 31.5 || m["WifiDbm"] != -48 || m["WifiDrops24h"] != 2 {
		t.Fatalf("metrics %v", m)
	}

	// Disconnected 6 minutes ago: offline, pushed to the admin's phone only.
	store.p().presence = Presence{Event: "disconnected", AtMS: t0.Add(-6 * time.Minute).UnixMilli()}
	a2, _, _, _, _ := linkAlerter(t, 8*time.Minute)
	a.Now = a2.Now // same clock, older report
	a.DoorLink = a2.DoorLink
	res, err = a.CheckLink(ctx)
	if err != nil || res.Online || res.Action != "offline" || res.Sent != 1 {
		t.Fatalf("offline: %+v %v", res, err)
	}
	got := push.sent["https://web.push.apple.com/me"]
	if got.Title != "Garage controller is offline" || !strings.Contains(got.Body, "6 min") {
		t.Fatalf("offline push %+v", got)
	}
	if m := (*metrics)[len(*metrics)-1]; m["PiOnline"] != 0 || len(m) != 1 {
		t.Fatalf("offline metrics %v: no stale readings", m)
	}

	// Five minutes later, still offline: no second push.
	push.sent = map[string]Notification{}
	*now = now.Add(5 * time.Minute)
	if res, _ = a.CheckLink(ctx); res.Action != "none" || len(push.sent) != 0 {
		t.Fatalf("still offline: %+v", res)
	}

	// Back: it reported again.
	a3, _, _, _, _ := linkAlerter(t, -5*time.Minute+10*time.Second)
	a.DoorLink = a3.DoorLink
	a.Now = func() time.Time { _ = a3.Now(); return *now }
	res, err = a.CheckLink(ctx)
	if err != nil || !res.Online || res.Action != "online" || res.Sent != 1 {
		t.Fatalf("back online: %+v %v", res, err)
	}
	if got := push.sent["https://web.push.apple.com/me"]; got.Title != "Garage controller is back online" || got.Body != "It was offline for 11 min." {
		t.Fatalf("online push %+v", got)
	}
}

func TestEMFLine(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(EMFLine(t0, "1", map[string]float64{"PiOnline": 1, "WifiDrops24h": 3}), &doc); err != nil {
		t.Fatal(err)
	}
	aws := doc["_aws"].(map[string]any)
	cw := aws["CloudWatchMetrics"].([]any)[0].(map[string]any)
	if doc["Door"] != "1" || doc["PiOnline"] != float64(1) || cw["Namespace"] != "garaged" || aws["Timestamp"] != float64(t0.UnixMilli()) {
		t.Fatalf("%v", doc)
	}
	if len(cw["Metrics"].([]any)) != 2 {
		t.Fatalf("metrics %v", cw["Metrics"])
	}
}

func TestPausedAnswers(t *testing.T) {
	ack := &Ack{OK: false, Code: "paused", State: "OPEN"}
	if got := commandSpeech("close", ack); got != pausedSpeech {
		t.Fatalf("speech %q", got)
	}
	if r := googleAckResult("close", ack); r.Status != "ERROR" || r.ErrorCode != "obstructionDetected" {
		t.Fatalf("google %+v", r)
	}
}
