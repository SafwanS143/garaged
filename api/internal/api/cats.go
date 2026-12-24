package api

// Cats in the garage at night (session 16, docs/vision.md).
//
// Each person turns cat alerts on for themselves, and picks their own hours.
// The Pi's night watch looks for a cat during anyone's hours, and publishes
// one message per visit on <prefix>/detections, photo included. An IoT rule
// hands it to the alerts Lambda (HandleDetection): the photo goes to the
// private snapshots bucket (deleted after 7 days), the visit to the activity
// log, and a notification to the phones of the people whose hours it is, at
// most one per their cooldown.
//
//	PUT /me/cat-alerts {on, hours, cooldown_min}   yours (GET /me has them)
//	GET /doors/{door}/detections/{id}/photo        a 60 s link to the photo
//
// The message is as untrusted as anything from outside: a taken-over Pi can
// add made-up visits to the log, and nothing else.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

const (
	catPhotoDays = 7 // infra/main/snapshots.tf deletes photos after this
	catPhotoMax  = 100_000
	// The Pi keeps a message for a day while it's offline.
	catMaxAge = 25 * time.Hour
	// Older than this when it gets here: in the log, but no notification.
	catPushAge = 30 * time.Minute
)

// Cat is one visit in the activity log.
type Cat struct {
	AtMS  int64 // also its id: "d-<AtMS>"
	Score float64
	Model string
	Photo bool // stored in S3
}

// CatStore is what HandleDetection writes.
type CatStore interface {
	// PutCat adds a visit to the activity log; false: it's already there.
	PutCat(ctx context.Context, door string, c Cat) (bool, error)
	// ClaimCatPush takes the right to notify one person; false: they were
	// notified less than cooldown ago.
	ClaimCatPush(ctx context.Context, door, sub string, now time.Time, cooldown time.Duration) (bool, error)
}

// PhotoSaver writes a photo to the snapshots bucket.
type PhotoSaver interface {
	SavePhoto(ctx context.Context, key string, jpeg []byte) error
}

var (
	catIDRE    = regexp.MustCompile(`^d-(\d{13})$`)
	catModelRE = regexp.MustCompile(`^[\w.-]{1,40}$`)
)

func catID(atMS int64) string { return fmt.Sprintf("d-%013d", atMS) }

// catPhotoKey is under door-<n>/, the only prefix the Lambdas may use.
func catPhotoKey(door, id string) string { return "door-" + door + "/" + id + ".jpg" }

type detectionMessage struct {
	Type  string  `json:"type"` // "detection", added by the IoT rule
	ID    string  `json:"id"`
	Kind  string  `json:"kind"`
	Score float64 `json:"score"`
	Model string  `json:"model"`
	JPEG  []byte  `json:"jpeg"` // base64
}

// IsDetection tells the IoT rule's events from the 5-minute schedule's.
func IsDetection(raw []byte) bool {
	var m struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(raw, &m) == nil && m.Type == "detection"
}

// parseDetection checks a message. The errors never quote it: it's a photo
// of somebody's garage, and errors are logged.
func parseDetection(raw []byte, now time.Time) (Cat, []byte, error) {
	var m detectionMessage
	if json.Unmarshal(raw, &m) != nil {
		return Cat{}, nil, errors.New("not a detection message")
	}
	id := catIDRE.FindStringSubmatch(m.ID)
	switch {
	case id == nil:
		return Cat{}, nil, errors.New("bad id")
	case m.Kind != "cat":
		return Cat{}, nil, errors.New("not a cat")
	case m.Score < 0 || m.Score > 1 || !catModelRE.MatchString(m.Model):
		return Cat{}, nil, errors.New("bad score or model")
	case len(m.JPEG) > catPhotoMax || !bytes.HasPrefix(m.JPEG, []byte{0xff, 0xd8, 0xff}):
		return Cat{}, nil, errors.New("not a JPEG, or too big")
	}
	at, _ := strconv.ParseInt(id[1], 10, 64)
	if age := now.Sub(time.UnixMilli(at)); age > catMaxAge || age < -5*time.Minute {
		return Cat{}, nil, fmt.Errorf("from the wrong time (%s old)", age.Round(time.Second))
	}
	return Cat{AtMS: at, Score: m.Score, Model: m.Model}, m.JPEG, nil
}

// CatResult is one message's outcome, logged as one line.
type CatResult struct {
	ID     string `json:"id,omitempty"`
	Action string `json:"action"` // "push", or why not: "off", "duplicate", "old", "no_phones", "cooldown"
	Photo  bool   `json:"photo"`
	Sent   int    `json:"sent"`
	Gone   int    `json:"removed"`
	Failed int    `json:"failed"`
}

// HandleDetection stores one visit and tells whoever wants to know.
func (a *Alerter) HandleDetection(ctx context.Context, raw []byte) (CatResult, error) {
	now := time.Now()
	if a.Now != nil {
		now = a.Now()
	}
	c, jpeg, err := parseDetection(raw, now)
	if err != nil {
		return CatResult{Action: "refused"}, err
	}
	res := CatResult{ID: catID(c.AtMS)}
	people, err := a.Store.ListPeople(ctx)
	if err != nil {
		return res, fmt.Errorf("people: %w", err)
	}
	var want []Person
	for _, p := range people {
		if p.wantsCats() && p.Cats.at(time.UnixMilli(c.AtMS).In(a.zone())) {
			want = append(want, p)
		}
	}
	if len(want) == 0 { // switched off, or other hours, since the Pi saw it
		res.Action = "off"
		return res, nil
	}

	// The photo first, so the log never offers one that isn't there. Without
	// it the visit still counts.
	if err := a.Photos.SavePhoto(ctx, catPhotoKey(a.Door, res.ID), jpeg); err != nil {
		a.logger().Error("cat photo not saved", "err", err, "id", res.ID)
	} else {
		c.Photo, res.Photo = true, true
	}
	added, err := a.Store.PutCat(ctx, a.Door, c)
	if err != nil {
		return res, fmt.Errorf("activity log: %w", err)
	}
	age := now.Sub(time.UnixMilli(c.AtMS))
	switch {
	case !added: // garaged sends a day's messages again after a restart
		res.Action = "duplicate"
		return res, nil
	case age > catPushAge:
		res.Action = "old"
		return res, nil
	}

	all, err := a.Store.ListPushSubs(ctx, "") // before claiming, like Check
	if err != nil {
		return res, fmt.Errorf("push subs: %w", err)
	}
	phones := map[string][]PushSub{}
	for _, s := range all {
		phones[s.Person] = append(phones[s.Person], s)
	}
	var subs []PushSub
	var failed []error // one person's failed claim doesn't cost the others theirs
	res.Action = "no_phones"
	for _, p := range want {
		if len(phones[p.Sub]) == 0 {
			continue
		}
		won, err := a.Store.ClaimCatPush(ctx, a.Door, p.Sub, now, time.Duration(p.Cats.CooldownMin)*time.Minute)
		if err != nil {
			failed = append(failed, fmt.Errorf("claim: %w", err))
			continue
		}
		res.Action = "cooldown"
		if won {
			subs = append(subs, phones[p.Sub]...)
		}
	}
	if len(subs) == 0 {
		return res, errors.Join(failed...)
	}
	res.Action = "push"
	// Kept half a day for a phone that's off at night: a cat shut in the
	// garage is still news in the morning.
	o := PushOptions{TTL: 12 * time.Hour, Urgency: "high", Topic: "door-" + a.Door + "-cat"}
	pr := sendAll(ctx, a.Push, a.Store, subs, catNotification(a.Door, c, age), o, now, a.logger())
	res.Sent, res.Gone, res.Failed = pr.Sent, pr.Removed, pr.Failed
	return res, errors.Join(failed...)
}

func catNotification(door string, c Cat, age time.Duration) Notification {
	n := Notification{Title: "Cat in the garage", Body: "Tap to see the photo.", Tag: "door-" + door + "-cat", URL: "/#/activity?cat=" + catID(c.AtMS)}
	if !c.Photo {
		n.Body = "The photo couldn't be saved. Tap to check the camera."
		n.URL = "/#/"
	}
	if age >= 2*time.Minute {
		n.Body = "Seen " + durationWords(age) + " ago. " + n.Body
	}
	return n
}

// getCatPhoto is GET /doors/{door}/detections/{id}/photo. Only signs a link:
// the id can only ever name a cat photo, and S3 says if it's gone.
func (h *Handler) getCatPhoto(ctx context.Context, id string, c *Caller, log *slog.Logger) response {
	if c.Kind != "person" {
		return errorResponse(403, "forbidden", "photos are only in the app")
	}
	m := catIDRE.FindStringSubmatch(id)
	if m == nil {
		return errorResponse(404, "no_photo", "no such photo")
	}
	at, _ := strconv.ParseInt(m[1], 10, 64)
	if h.now().Sub(time.UnixMilli(at)) > catPhotoDays*24*time.Hour {
		return errorResponse(404, "no_photo", "photos are deleted after 7 days")
	}
	url, err := h.Photos.ViewURL(ctx, catPhotoKey(h.Cfg.Door, id), h.Cfg.ViewURLTTL)
	if err != nil {
		log.Error("presign get failed", "err", err)
		return errorResponse(502, "store_error", "couldn't get the photo; try again")
	}
	return jsonResponse(200, map[string]any{"id": id, "url": url, "expires_in": int(h.Cfg.ViewURLTTL.Seconds())})
}

// -- each person's settings ----------------------------------------------------------------

// CatAlerts are one person's.
type CatAlerts struct {
	On          bool
	Hours       string // "02:00-04:00", garage time
	CooldownMin int    // at most one notification per this long
}

// CatAlertsChange is a PUT body: nil fields stay as they are.
type CatAlertsChange struct {
	On          *bool   `json:"on"`
	Hours       *string `json:"hours"`
	CooldownMin *int    `json:"cooldown_min"`
}

// DefaultCatAlerts: off, for everyone, until they turn them on.
var DefaultCatAlerts = CatAlerts{Hours: "02:00-04:00", CooldownMin: 30}

const (
	MinCatCooldownMin = 10
	MaxCatCooldownMin = 240
)

var catHoursRE = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d-([01]\d|2[0-3]):[0-5]\d$`)

// validCatHours: "02:00-04:00", the garage's local time; past midnight is
// fine, all day isn't (device/garaged/hours.py reads the same).
func validCatHours(v string) bool {
	from, to, _ := strings.Cut(v, "-")
	return catHoursRE.MatchString(v) && from != to
}

// at says whether t, in the garage's time zone, is inside the hours.
func (c CatAlerts) at(t time.Time) bool {
	from, to, _ := strings.Cut(c.Hours, "-")
	now := t.Format("15:04") // zero-padded, so text order is time order
	if from <= to {
		return from <= now && now < to
	}
	return now >= from || now < to
}

func (p Person) wantsCats() bool { return p.Status == StatusActive && p.Cats.On }

// zone is the garage's time zone (UTC if nobody said).
func (a *Alerter) zone() *time.Location {
	if a.Zone != nil {
		return a.Zone
	}
	return time.UTC
}

// ACLVision is the night watch's part of the retained config message:
// everyone's hours, nobody's names. None: don't look at all.
type ACLVision struct {
	Hours []string `json:"hours"`
}

func watchHours(people []Person) []string {
	hours := []string{}
	for _, p := range people {
		if p.wantsCats() {
			hours = append(hours, p.Cats.Hours)
		}
	}
	slices.Sort(hours)
	return slices.Compact(hours)
}

// Apply returns s with the change made.
func (c CatAlertsChange) Apply(s CatAlerts) CatAlerts {
	if c.On != nil {
		s.On = *c.On
	}
	if c.Hours != nil {
		s.Hours = *c.Hours
	}
	if c.CooldownMin != nil {
		s.CooldownMin = *c.CooldownMin
	}
	return s
}

// validate returns what's wrong with the change, or "".
func (c CatAlertsChange) validate() string {
	if c == (CatAlertsChange{}) {
		return "send at least one setting to change"
	}
	if v := c.Hours; v != nil && !validCatHours(*v) {
		return `hours must be like "02:00-04:00", with two different times`
	}
	if v := c.CooldownMin; v != nil && (*v < MinCatCooldownMin || *v > MaxCatCooldownMin) {
		return fmt.Sprintf("cooldown_min must be %d-%d minutes", MinCatCooldownMin, MaxCatCooldownMin)
	}
	return ""
}

func describeCatChange(old, cur CatAlerts) string {
	var parts []string
	if old.On != cur.On {
		parts = append(parts, fmt.Sprintf("on %t -> %t", old.On, cur.On))
	}
	if old.Hours != cur.Hours {
		parts = append(parts, fmt.Sprintf("hours %s -> %s", old.Hours, cur.Hours))
	}
	if old.CooldownMin != cur.CooldownMin {
		parts = append(parts, fmt.Sprintf("cooldown_min %d -> %d", old.CooldownMin, cur.CooldownMin))
	}
	return strings.Join(parts, "; ")
}

func catAlertsBody(c CatAlerts) map[string]any {
	return map[string]any{
		"on": c.On, "hours": c.Hours, "cooldown_min": c.CooldownMin,
		"limits": map[string]any{"cooldown_min": map[string]int{"min": MinCatCooldownMin, "max": MaxCatCooldownMin}},
	}
}

// putCatAlerts is PUT /me/cat-alerts: only ever the caller's own.
func (h *Handler) putCatAlerts(ctx context.Context, req events.APIGatewayV2HTTPRequest, c *Caller, log *slog.Logger) (response, []any) {
	if c.Kind != "person" {
		return errorResponse(403, "forbidden", "only someone signed in to the app can have cat alerts"), nil
	}
	var change CatAlertsChange
	if msg := readStrictJSON(req, &change); msg != "" {
		return errorResponse(400, "bad_request", msg), nil
	}
	if msg := change.validate(); msg != "" {
		return errorResponse(400, "bad_request", msg), nil
	}
	old, cur, err := h.Store.SetCatAlerts(ctx, c.ID, change, h.now())
	if err != nil {
		log.Error("cat alerts not saved", "err", err)
		return errorResponse(502, "store_error", "couldn't save your cat alerts; try again"), nil
	}
	detail := describeCatChange(old, cur)
	if detail != "" {
		h.auditAdmin(ctx, c, "cat_alerts.update", c.ID, detail, log)
	}
	body := catAlertsBody(cur)
	if change.On != nil || change.Hours != nil {
		// Even if nothing changed: saving again retries a failed send.
		body["sent_to_garage"] = h.publishACL(ctx, "cat hours", log)
	}
	return jsonResponse(200, body), []any{"change", detail}
}
