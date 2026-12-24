package api

// Cats in the garage at night (session 16, docs/vision.md).
//
// The Pi's night watch looks for a cat during the hours an admin sets, and
// publishes one message per visit on <prefix>/detections, photo included. An
// IoT rule hands it to the alerts Lambda (HandleDetection): the photo goes
// to the private snapshots bucket (deleted after 7 days), the visit to the
// activity log, and a notification to the admins' phones, at most one per
// cat_cooldown_min.
//
//	GET /doors/{door}/detections/{id}/photo   a 60 s link to the photo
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
	"strconv"
	"strings"
	"time"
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
	// ClaimCatPush takes the right to notify; false: someone was notified
	// less than cooldown ago.
	ClaimCatPush(ctx context.Context, door string, now time.Time, cooldown time.Duration) (bool, error)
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
	Action string `json:"action"` // "push", or why not: "off", "duplicate", "cooldown", "old"
	Photo  bool   `json:"photo"`
	Sent   int    `json:"sent"`
	Gone   int    `json:"removed"`
	Failed int    `json:"failed"`
}

// HandleDetection stores one visit and tells the admins.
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
	set, err := a.Store.GetSettings(ctx, a.Door)
	if err != nil {
		return res, fmt.Errorf("settings: %w", err)
	}
	if !set.CatAlerts { // switched off since the Pi saw it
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

	subs, err := adminSubs(ctx, a.Store, "") // before claiming, like Check
	if err != nil {
		return res, err
	}
	won, err := a.Store.ClaimCatPush(ctx, a.Door, now, time.Duration(set.CatCooldownMin)*time.Minute)
	if err != nil {
		return res, fmt.Errorf("claim: %w", err)
	}
	if !won {
		res.Action = "cooldown"
		return res, nil
	}
	res.Action = "push"
	// Kept half a day for a phone that's off at night: a cat shut in the
	// garage is still news in the morning.
	o := PushOptions{TTL: 12 * time.Hour, Urgency: "high", Topic: "door-" + a.Door + "-cat"}
	pr := sendAll(ctx, a.Push, a.Store, subs, catNotification(a.Door, c, age), o, now, a.logger())
	res.Sent, res.Gone, res.Failed = pr.Sent, pr.Removed, pr.Failed
	return res, nil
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

// -- settings ----------------------------------------------------------------------------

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

// ACLVision is the night watch's part of the retained config message.
type ACLVision struct {
	Cats  bool   `json:"cats"`
	Hours string `json:"hours"`
}
