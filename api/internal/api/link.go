package api

// The Pi's link and health, checked by the same 5-minute run as the
// open-too-long alert (api/cmd/alerts), right after it.
//
// Offline: IoT Core publishes a lifecycle event when the Pi's MQTT
// connection drops (within ~45 s: keepalive 30 s), and an IoT rule stores
// the latest one in the settings table ("door-1#presence"). The Pi counts as
// offline when that says disconnected for OfflineAfter with no report since,
// or when its last report is older than StaleAfter (connected but garaged
// isn't reporting, or a lost lifecycle event). Lifecycle events can arrive
// out of order, hence the "no report since" check.
//
// Each change (offline, back online) is claimed in DynamoDB first, like the
// open alert, and pushed once to the admins: family can't fix a Pi.
//
// Every run also emits CloudWatch metrics (embedded metric format, so no
// PutMetricData calls): PiOnline, and the Pi's CPU temperature, Wi-Fi signal
// and Wi-Fi drops in the last 24 h from its last report. The alarms in
// infra/main/observability.tf watch them.

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// OfflineAfter is how long the Pi must be disconnected before it counts as
// offline: a Wi-Fi blip or a garaged restart shouldn't page anyone.
const OfflineAfter = 5 * time.Minute

// Presence is the last IoT Core lifecycle event for the Pi's client ID.
type Presence struct {
	Event string // "connected" or "disconnected"; "" if none stored yet
	AtMS  int64
}

// LinkState is what the last link alert said.
type LinkState struct {
	Exists  bool
	Offline bool
	SinceMS int64 // when the Pi went offline (or came back)
}

// LinkStore is what the link check reads and writes.
type LinkStore interface {
	GetPresence(ctx context.Context, door string) (Presence, error)
	GetLinkState(ctx context.Context, door string) (LinkState, error)
	// ClaimLink stores next only if the stored state is still prev.
	ClaimLink(ctx context.Context, door string, prev, next LinkState) (bool, error)
}

// LinkResult is one run's outcome, logged as one line.
type LinkResult struct {
	Online     bool   `json:"online"`
	Why        string `json:"why"`
	ReportAgeS int64  `json:"report_age_s"`
	Action     string `json:"action"` // "none", "offline" or "online"
	Sent       int    `json:"sent"`
	Gone       int    `json:"removed"`
	Failed     int    `json:"failed"`
}

// decideLink is the rule, without I/O.
func decideLink(now time.Time, reportedAt float64, p Presence, staleAfter time.Duration) (offline bool, sinceMS int64, why string) {
	reportedMS := int64(reportedAt * 1000)
	if p.Event == "disconnected" && p.AtMS > reportedMS {
		if now.Sub(time.UnixMilli(p.AtMS)) >= OfflineAfter {
			return true, p.AtMS, "disconnected"
		}
		return false, 0, "disconnected moments ago"
	}
	if now.Sub(time.UnixMilli(reportedMS)) > staleAfter {
		return true, reportedMS, "no report"
	}
	return false, 0, "reporting"
}

// CheckLink checks the Pi's link, emits the health metrics, and pushes to
// the admins when the Pi goes offline or comes back.
func (a *Alerter) CheckLink(ctx context.Context) (LinkResult, error) {
	now := time.Now()
	if a.Now != nil {
		now = a.Now()
	}
	raw, err := a.DoorLink.Shadow(ctx)
	if err != nil {
		return LinkResult{Action: "none", Why: "no shadow"}, nil
	}
	var doc shadowDoc
	if err := json.Unmarshal(raw, &doc); err != nil || doc.State.Reported == nil {
		return LinkResult{Action: "none", Why: "no report"}, nil
	}
	rep := doc.State.Reported
	links := a.Store
	presence, err := links.GetPresence(ctx, a.Door)
	if err != nil {
		return LinkResult{}, fmt.Errorf("presence: %w", err)
	}
	offline, since, why := decideLink(now, rep.ReportedAt, presence, a.StaleAfter)
	res := LinkResult{Online: !offline, Why: why, Action: "none", ReportAgeS: int64(unixSeconds(now) - rep.ReportedAt)}
	a.emitHealth(now, !offline, rep.Health)

	last, err := links.GetLinkState(ctx, a.Door)
	if err != nil {
		return res, fmt.Errorf("link state: %w", err)
	}
	if offline == last.Offline {
		return res, nil // no change (and a first run with the Pi online says nothing)
	}
	if !offline {
		since = now.UnixMilli()
	}
	next := LinkState{Exists: true, Offline: offline, SinceMS: since}
	won, err := links.ClaimLink(ctx, a.Door, last, next)
	if err != nil {
		return res, fmt.Errorf("claim: %w", err)
	}
	if !won {
		return res, nil
	}
	res.Action = "online"
	if offline {
		res.Action = "offline"
	}

	subs, err := a.adminPhones(ctx)
	if err != nil {
		return res, err
	}
	n := linkNotification(a.Door, offline, now.Sub(time.UnixMilli(last.SinceMS)), now.Sub(time.UnixMilli(since)))
	o := PushOptions{TTL: time.Hour, Urgency: "high", Topic: "door-" + a.Door + "-link"}
	pr := sendAll(ctx, a.Push, a.Store, subs, n, o, now, a.logger())
	res.Sent, res.Gone, res.Failed = pr.Sent, pr.Removed, pr.Failed
	return res, nil
}

// adminPhones are the phones of active admins.
func (a *Alerter) adminPhones(ctx context.Context) ([]PushSub, error) {
	people, err := a.Store.ListPeople(ctx)
	if err != nil {
		return nil, fmt.Errorf("people: %w", err)
	}
	admins := map[string]bool{}
	for _, p := range people {
		admins[p.Sub] = p.Status == StatusActive && p.Role == RoleAdmin
	}
	subs, err := a.Store.ListPushSubs(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("push subs: %w", err)
	}
	var out []PushSub
	for _, s := range subs {
		if admins[s.Person] {
			out = append(out, s)
		}
	}
	return out, nil
}

// linkNotification words it. offlineFor: how long it had been offline (for
// "back online"); downFor: how long it has been offline now.
func linkNotification(door string, offline bool, offlineFor, downFor time.Duration) Notification {
	if offline {
		return Notification{
			Title: "Garage controller is offline",
			Body:  "No word from the garage Pi for " + durationWords(downFor) + ". The app and voice can't move the door until it's back; the wall button and remotes still work.",
			Tag:   "door-" + door + "-link", URL: "/#/",
		}
	}
	return Notification{
		Title: "Garage controller is back online",
		Body:  "It was offline for " + durationWords(offlineFor) + ".",
		Tag:   "door-" + door + "-link", URL: "/#/",
	}
}

// Health metrics (CloudWatch namespace "garaged", dimension Door). The Pi's
// readings are only emitted while it's online: an old reading would look
// current on the graph.
func (a *Alerter) emitHealth(now time.Time, online bool, h map[string]any) {
	if a.Metrics == nil {
		return
	}
	m := map[string]float64{"PiOnline": 0}
	if online {
		m["PiOnline"] = 1
		for key, name := range map[string]string{"cpu_c": "CpuTempC", "wifi_dbm": "WifiDbm", "wifi_drops_24h": "WifiDrops24h"} {
			if v, ok := h[key].(float64); ok {
				m[name] = v
			}
		}
	}
	a.Metrics(now, m)
}

// EMFLine is one CloudWatch embedded-metric-format log line: printed to
// stdout by a Lambda, CloudWatch turns it into metrics.
func EMFLine(now time.Time, door string, metrics map[string]float64) []byte {
	type def struct {
		Name string `json:"Name"`
		Unit string `json:"Unit"`
	}
	defs := []def{}
	doc := map[string]any{"Door": door}
	for name, v := range metrics {
		unit := "None"
		if name == "WifiDrops24h" {
			unit = "Count"
		}
		defs = append(defs, def{name, unit})
		doc[name] = v
	}
	doc["_aws"] = map[string]any{
		"Timestamp": now.UnixMilli(),
		"CloudWatchMetrics": []any{map[string]any{
			"Namespace":  "garaged",
			"Dimensions": [][]string{{"Door"}},
			"Metrics":    defs,
		}},
	}
	b, _ := json.Marshal(doc)
	return b
}
