package api

// The open-too-long alert. EventBridge Scheduler runs Alerter.Check every 5
// minutes (api/cmd/alerts). It reads what the Pi last reported, and if the
// door has been OPEN or PARTIAL for open_alert_min it pushes to every phone
// of everyone with access: one alert per opening, then a reminder every
// open_reminder_min until it closes.
//
// The reed switches see the door move whatever moved it, so a door left open
// from the wall button or a remote is caught too. A stale report (the Pi is
// offline) sends nothing: the offline alarm (session 11) covers that.
//
// Each send is claimed in DynamoDB first (a conditional write), so a retried
// or overlapping run can't push the same alert twice.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"
)

// AlertState is the last alert sent for a door.
type AlertState struct {
	Exists       bool
	StateSinceMS int64 // which opening it was about (the shadow's state_since)
	SentAtMS     int64
	Count        int // 1 for the alert, +1 per reminder
}

// AlertStore is what the checker reads and writes.
type AlertStore interface {
	pushStore
	LinkStore
	TravelStore
	CatStore
	GetSettings(ctx context.Context, door string) (Settings, error)
	ListPushSubs(ctx context.Context, person string) ([]PushSub, error)
	ListPeople(ctx context.Context) ([]Person, error)
	GetAlertState(ctx context.Context, door string) (AlertState, error)
	// ClaimAlert stores next only if the stored state is still prev (or there
	// is none and prev doesn't exist). false: another run got there first.
	ClaimAlert(ctx context.Context, door string, prev, next AlertState) (bool, error)
}

// Alerter checks one door.
type Alerter struct {
	Door          string
	StaleAfter    time.Duration // report older than this: the Pi is offline
	AlertFloorMin int           // open_alert_min is never taken below this
	Store         AlertStore
	DoorLink      DoorLink // for the shadow
	Push          Pusher
	Photos        PhotoSaver     // cat photos (cats.go)
	Zone          *time.Location // the garage's, for cat hours; nil: UTC
	Log           *slog.Logger
	Now           func() time.Time
	// Metrics, if set, records CloudWatch metrics (cmd/alerts prints EMFLine).
	Metrics func(now time.Time, m map[string]float64)
	// Home access (lan.go): the allow-list is published again once a day,
	// so the Pi's copy never goes stale while nothing changes. "" = off.
	LanRPID     string
	TopicPrefix string
	// The daily maintenance check (travel_check.go); nil Weather = off.
	Weather Weather
	// Email, if set, sends the owner an email (the alarms' SNS topic).
	Email func(ctx context.Context, subject, body string) error
}

// ACLRefreshHour is the UTC hour of the daily allow-list publish (04:00 in
// Toronto in winter). The schedule runs every 5 minutes, so exactly one run
// falls in its first 5 minutes.
const ACLRefreshHour = 9

// RefreshACL publishes the allow-list if this run is the daily one.
func (a *Alerter) RefreshACL(ctx context.Context) (bool, error) {
	now := time.Now()
	if a.Now != nil {
		now = a.Now()
	}
	now = now.UTC()
	if a.LanRPID == "" || now.Hour() != ACLRefreshHour || now.Minute() >= 5 {
		return false, nil
	}
	pub, ok := a.DoorLink.(RetainedPublisher)
	if !ok {
		return false, errors.New("door link can't publish retained messages")
	}
	n, err := PublishACL(ctx, a.Store, pub, a.TopicPrefix, a.Door, a.LanRPID, now)
	if err != nil {
		return false, err
	}
	a.logger().Info("allow-list published", "people", n, "why", "daily")
	return true, nil
}

// reminderSlack lets a reminder go out on the run closest to when it's due:
// the schedule runs every 5 minutes, give or take a few seconds.
const reminderSlack = time.Minute

// AlertResult is one run's outcome, logged as one line.
type AlertResult struct {
	Action string `json:"action"` // "none", "alert" or "reminder"
	Why    string `json:"why"`
	State  string `json:"state,omitempty"`
	OpenS  int64  `json:"open_s,omitempty"`
	Sent   int    `json:"sent"`
	Gone   int    `json:"removed"`
	Failed int    `json:"failed"`
}

// doorReport is the part of the shadow the check needs.
type doorReport struct {
	State      string
	StateSince float64 // unix seconds
	ReportedAt float64
	Source     string
}

// decideAlert is the whole rule, without I/O.
func decideAlert(now time.Time, r doorReport, s Settings, floorMin int, last AlertState, staleAfter time.Duration) (action, why string) {
	at := unixSeconds(now)
	if at-r.ReportedAt > staleAfter.Seconds() {
		return "none", "stale report: the Pi is offline"
	}
	if r.State != "OPEN" && r.State != "PARTIAL" {
		return "none", "door is " + r.State
	}
	openFor := time.Duration((at - r.StateSince) * float64(time.Second))
	if openFor < time.Duration(alertAfterMin(s, floorMin))*time.Minute {
		return "none", "not open long enough"
	}
	if !last.Exists || last.StateSinceMS != sinceMS(r.StateSince) {
		return "alert", "open past open_alert_min"
	}
	if s.OpenReminderMin <= 0 {
		return "none", "already alerted; reminders off"
	}
	if now.Sub(time.UnixMilli(last.SentAtMS)) < time.Duration(s.OpenReminderMin)*time.Minute-reminderSlack {
		return "none", "reminder not due"
	}
	return "reminder", "open past the next reminder"
}

// alertAfterMin is open_alert_min, never under the floor (so a test value of
// 2 can't outlive the test once the floor is back to 15).
func alertAfterMin(s Settings, floorMin int) int {
	return max(s.OpenAlertMin, floorMin, 1)
}

func sinceMS(stateSince float64) int64 { return int64(math.Floor(stateSince * 1000)) }

// Check runs the rule once and sends what's due.
func (a *Alerter) Check(ctx context.Context) (AlertResult, error) {
	now := time.Now()
	if a.Now != nil {
		now = a.Now()
	}
	r, err := a.report(ctx)
	if errors.Is(err, ErrNoShadow) {
		return AlertResult{Action: "none", Why: "no report yet"}, nil
	}
	if err != nil {
		return AlertResult{}, err
	}
	set, err := a.Store.GetSettings(ctx, a.Door)
	if err != nil {
		return AlertResult{}, fmt.Errorf("settings: %w", err)
	}
	last, err := a.Store.GetAlertState(ctx, a.Door)
	if err != nil {
		return AlertResult{}, fmt.Errorf("alert state: %w", err)
	}
	action, why := decideAlert(now, r, set, a.AlertFloorMin, last, a.StaleAfter)
	res := AlertResult{Action: action, Why: why, State: r.State}
	if action == "none" {
		return res, nil
	}
	openFor := now.Sub(time.UnixMilli(sinceMS(r.StateSince)))
	res.OpenS = int64(openFor.Seconds())

	// Who to tell, before claiming: if this fails, the next run sends it.
	subs, err := a.recipients(ctx)
	if err != nil {
		return res, err
	}
	next := AlertState{Exists: true, StateSinceMS: sinceMS(r.StateSince), SentAtMS: now.UnixMilli(), Count: 1}
	if action == "reminder" {
		next.Count = last.Count + 1
	}
	won, err := a.Store.ClaimAlert(ctx, a.Door, last, next)
	if err != nil {
		return res, fmt.Errorf("claim: %w", err)
	}
	if !won {
		res.Action, res.Why = "none", "another run sent it"
		return res, nil
	}

	n := alertNotification(a.Door, r, openFor, action == "reminder")
	// TTL: an alert that waited longer than this on a phone that was off is
	// old news; the next reminder says it better. Topic: a newer one replaces
	// an undelivered older one.
	o := PushOptions{TTL: 15 * time.Minute, Urgency: "high", Topic: "door-" + a.Door + "-open"}
	pr := sendAll(ctx, a.Push, a.Store, subs, n, o, now, a.logger())
	res.Sent, res.Gone, res.Failed = pr.Sent, pr.Removed, pr.Failed
	return res, nil
}

func (a *Alerter) report(ctx context.Context) (doorReport, error) {
	raw, err := a.DoorLink.Shadow(ctx)
	if err != nil {
		return doorReport{}, err
	}
	var doc shadowDoc
	if err := json.Unmarshal(raw, &doc); err != nil || doc.State.Reported == nil || doc.State.Reported.State == "" {
		return doorReport{}, ErrNoShadow
	}
	rep := doc.State.Reported
	return doorReport{State: rep.State, StateSince: rep.StateSince, ReportedAt: rep.ReportedAt, Source: rep.Source}, nil
}

// recipients are the phones of everyone who may use the garage right now:
// a restricted or removed person gets nothing.
func (a *Alerter) recipients(ctx context.Context) ([]PushSub, error) {
	people, err := a.Store.ListPeople(ctx)
	if err != nil {
		return nil, fmt.Errorf("people: %w", err)
	}
	active := map[string]bool{}
	for _, p := range people {
		active[p.Sub] = p.Status == StatusActive
	}
	subs, err := a.Store.ListPushSubs(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("push subs: %w", err)
	}
	var out []PushSub
	for _, s := range subs {
		if active[s.Person] {
			out = append(out, s)
		}
	}
	return out, nil
}

func (a *Alerter) logger() *slog.Logger {
	if a.Log != nil {
		return a.Log
	}
	return slog.Default()
}

// alertNotification words it. No clock times: the Lambda runs in UTC, and
// "how long" is what matters.
func alertNotification(door string, r doorReport, openFor time.Duration, reminder bool) Notification {
	what := "open"
	if r.State == "PARTIAL" {
		what = "part-way open"
	}
	title := "Garage has been " + what + " for " + durationWords(openFor)
	if reminder {
		title = "Garage is still " + what + ": " + durationWords(openFor)
	}
	body := "Tap to check the camera or close it."
	if who := sourceWords(r.Source); who != "" {
		body = "Opened by " + who + ". " + body
	}
	return Notification{Title: title, Body: body, Tag: "door-" + door + "-open", URL: "/#/"}
}

// durationWords: "45 min", "1 h 30 min", "2 h", "3 days" (web/src/logic.ts
// forHowLong says it the same way).
func durationWords(d time.Duration) string {
	m := int(d.Minutes())
	switch {
	case m < 60:
		return fmt.Sprintf("%d min", max(m, 1))
	case m < 48*60:
		if m%60 == 0 {
			return fmt.Sprintf("%d h", m/60)
		}
		return fmt.Sprintf("%d h %d min", m/60, m%60)
	}
	return fmt.Sprintf("%d days", m/(24*60))
}

// sourceWords is who moved the door, as the app says it (logic.ts sourceLabel).
func sourceWords(source string) string {
	switch source {
	case "local":
		return "the wall button or a remote"
	case "cli":
		return "the garage Pi"
	}
	inner, ok := strings.CutSuffix(source, ")")
	if !ok {
		return ""
	}
	if name, ok := strings.CutPrefix(inner, "app ("); ok && name != "" {
		return name + ", from the app"
	}
	if name, ok := strings.CutPrefix(inner, "voice ("); ok && name != "" {
		return name + ", by voice"
	}
	if name, ok := strings.CutPrefix(inner, "google ("); ok && name != "" {
		return name + ", with Google"
	}
	return ""
}
