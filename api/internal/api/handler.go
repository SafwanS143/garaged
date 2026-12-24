package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

// Config is the handler's fixed settings.
type Config struct {
	Door        string        // the only door, "1"
	TopicPrefix string        // MQTT topics for it, "garage/door-1"
	CommandTTL  int           // seconds a command stays valid; the Pi caps it at 10
	Cooldown    time.Duration // one command per Cooldown per door
	HourlyMax   int           // and this many per clock hour
	StaleAfter  time.Duration // shadow older than this: the Pi is offline

	UploadURLTTL time.Duration // how long the Pi's presigned PUT is valid
	ViewURLTTL   time.Duration // how long a presigned GET for a photo is valid
	SnapshotWait time.Duration // no ack after this: the Pi didn't answer

	AlertFloorMin int // lowest open_alert_min an admin may set (15; lowered only to test)

	// GoogleShownAs, if set, is the name every Google Home command shows as
	// ("google (<name>)"), for a household that shares one person's link.
	// The audit log still records the linked account as the actor.
	GoogleShownAs string

	// A voice key's command waits this long for the Pi's ack after the
	// publish, so Siri can say what happened ("already closed"). The door
	// isn't held up: it's sent first. 0 = don't wait.
	VoiceAckWait  time.Duration
	GoogleAckWait time.Duration // the same for Google Home, which has its own deadline
	AckPoll       time.Duration // how often to look for the ack meanwhile
}

// DefaultConfig matches the design: 10 s ttl, 1 command / 3 s, 20 / hour, and
// two missed 5-minute heartbeats before the Pi counts as offline.
func DefaultConfig() Config {
	return Config{
		Door:        "1",
		TopicPrefix: "garage/door-1",
		CommandTTL:  10,
		Cooldown:    3 * time.Second,
		HourlyMax:   20,
		StaleAfter:  11 * time.Minute,

		UploadURLTTL: 60 * time.Second,
		ViewURLTTL:   60 * time.Second,
		SnapshotWait: 30 * time.Second,

		AlertFloorMin: 15,

		VoiceAckWait:  5 * time.Second,
		GoogleAckWait: 3 * time.Second,
		AckPoll:       150 * time.Millisecond,
	}
}

// Handler serves the API. Build it once per Lambda container.
type Handler struct {
	Cfg       Config
	Store     Store
	Door      DoorLink
	Photos    Photos
	Verifier  TokenVerifier // Cognito access tokens; nil = voice keys only
	Directory Directory     // the Cognito user pool, for the people admin routes
	Live      LiveVideo     // the door's live-video channel; nil = live video off
	Push      Pusher        // Web Push; nil = notifications off
	Google    TokenVerifier // access tokens from the Google Home client; nil = Google Home off
	// LanRPID is the app's host name, the relying party of the LAN
	// passkeys (lan.go); "" = home access off.
	LanRPID string
	// Metrics, if set, records CloudWatch metrics (cmd/lambda prints EMFLine).
	Metrics func(now time.Time, m map[string]float64)
	Log     *slog.Logger
	Now     func() time.Time                                 // defaults to time.Now
	NewID   func() string                                    // defaults to NewCommandID
	Sleep   func(ctx context.Context, d time.Duration) error // defaults to a timer
}

type response = events.APIGatewayV2HTTPResponse

// Handle is the Lambda entry point.
func (h *Handler) Handle(ctx context.Context, req events.APIGatewayV2HTTPRequest) (response, error) {
	start := h.now()
	log := h.logger().With("route", req.RouteKey, "request_id", req.RequestContext.RequestID)

	resp, attrs := h.route(ctx, req, log)

	attrs = append(attrs, "status", resp.StatusCode, "ms", h.now().Sub(start).Milliseconds())
	level := slog.LevelInfo
	if resp.StatusCode >= 500 {
		level = slog.LevelError
	}
	log.Log(ctx, level, "request", attrs...)
	return resp, nil
}

func (h *Handler) route(ctx context.Context, req events.APIGatewayV2HTTPRequest, log *slog.Logger) (response, []any) {
	if strings.Contains(req.RouteKey, "{door}") && req.PathParameters["door"] != h.Cfg.Door {
		return errorResponse(404, "no_door", "no such door"), nil
	}

	// Google Home has its own tokens (google.go).
	if req.RouteKey == "POST /google/fulfillment" {
		if h.Google == nil {
			return errorResponse(404, "no_route", "Google Home isn't set up"), nil
		}
		return h.googleFulfillment(ctx, req, log)
	}

	// Every other route needs a voice key or a signed-in person.
	c, refused := h.authenticate(ctx, req.Headers, log)
	if refused != nil {
		return *refused, nil
	}
	attrs := []any{"caller", c.Kind, "token_id", c.ID}
	if c.Kind == "person" {
		attrs = []any{"caller", c.Kind, "person", c.ID}
	}

	if strings.Contains(req.RouteKey, " /push/") {
		return h.push(ctx, req, c, log), attrs
	}

	if strings.Contains(req.RouteKey, " /admin/") {
		// Only signed-in admins. A voice key never gets here, whatever its scope.
		if !c.Admin {
			return errorResponse(403, "forbidden", "only an admin can do that"), attrs
		}
		return h.admin(ctx, req, c, log), attrs
	}

	switch req.RouteKey {
	case "GET /me":
		return h.getMe(ctx, c, log), attrs
	case "PUT /me/google-pin", "DELETE /me/google-pin":
		return h.putGooglePIN(ctx, req, c, log), attrs
	case "POST /me/lan-keys", "DELETE /me/lan-keys/{id}":
		resp, more := h.lanKeys(ctx, req, c, log)
		return resp, append(attrs, more...)
	case "PUT /me/cat-alerts":
		resp, more := h.putCatAlerts(ctx, req, c, log)
		return resp, append(attrs, more...)
	case "GET /doors/{door}/events":
		return h.getEvents(ctx, c, log), attrs
	case "POST /doors/{door}/commands":
		resp, more := h.postCommand(ctx, req, c, log)
		return resp, append(attrs, more...)
	case "GET /doors/{door}/status":
		h.recordProbe(ctx, req.Headers, c, log)
		return h.getStatus(ctx, c, log), attrs
	case "GET /doors/{door}/commands/{id}":
		return h.getCommand(ctx, req.PathParameters["id"], c, log), attrs
	case "POST /doors/{door}/snapshots":
		resp, more := h.postSnapshot(ctx, req, c, log)
		return resp, append(attrs, more...)
	case "GET /doors/{door}/snapshots/{id}":
		return h.getSnapshot(ctx, req.PathParameters["id"], c, log), attrs
	case "GET /doors/{door}/detections/{id}/photo":
		return h.getCatPhoto(ctx, req.PathParameters["id"], c, log), attrs
	case "POST /doors/{door}/live":
		resp, more := h.postLive(ctx, req, c, log)
		return resp, append(attrs, more...)
	case "GET /doors/{door}/settings":
		return h.getSettings(ctx, c, log), attrs
	case "GET /doors/{door}/health/travel":
		return h.getTravel(ctx, c, log), attrs
	case "POST /doors/{door}/health/travel/baseline":
		resp, more := h.postBaseline(ctx, req, c, log)
		return resp, append(attrs, more...)
	case "PUT /doors/{door}/settings":
		resp, more := h.putSettings(ctx, req, c, log)
		return resp, append(attrs, more...)
	}
	return errorResponse(404, "no_route", "no such route"), attrs
}

// -- POST /doors/{door}/commands ---------------------------------------------------

type commandRequest struct {
	Intent string `json:"intent"`
	// The app's "Press anyway" after the Pi answered `moving` (its camera
	// thinks the door is moving). Only people in the app may send it; the
	// Pi also ignores it from anything but an app source.
	ConfirmMotion bool `json:"confirm_motion"`
}

// commandMessage is what the Pi receives; docs/iot.md is the contract.
type commandMessage struct {
	ID       string  `json:"id"`
	Intent   string  `json:"intent"`
	IssuedAt float64 `json:"issued_at"`
	TTL      int     `json:"ttl"`
	Source   string  `json:"source"`
	// When API Gateway got the request: the Pi reports each hop's latency
	// from it (docs/observability.md).
	APIAt float64 `json:"api_at,omitempty"`
	// Skip the Pi's motion check (the app's "Press anyway"; docs/v2.md).
	ConfirmMotion bool `json:"confirm_motion,omitempty"`
}

func (h *Handler) postCommand(ctx context.Context, req events.APIGatewayV2HTTPRequest, c *Caller, log *slog.Logger) (response, []any) {
	cr, msg := parseCommandRequest(req)
	if msg != "" {
		return errorResponse(400, "bad_request", msg), nil
	}
	intent := cr.Intent
	confirm := cr.ConfirmMotion && c.Kind == "person" && intent == "press"
	rec, fail, attrs := h.sendCommandOpts(ctx, c, intent, req.RequestContext.HTTP.SourceIP, apiTime(req, h.now()), confirm, log)
	if fail != nil {
		return *fail, attrs
	}
	body := map[string]any{
		"id":        rec.ID,
		"intent":    intent,
		"status":    OutcomeSent,
		"issued_at": unixSeconds(rec.IssuedAt),
		"message":   "sent to the door; GET /doors/" + h.Cfg.Door + "/commands/" + rec.ID + " for the result",
	}
	// A shortcut gets one response to speak, so it waits for the Pi's answer.
	// The app polls for it instead.
	if c.Kind == "key" {
		t0 := h.now()
		ack := h.waitForAck(ctx, rec.ID, h.Cfg.VoiceAckWait)
		body["ack"] = ack
		body["speech"] = commandSpeech(intent, ack)
		attrs = append(attrs, "ack_wait_ms", h.now().Sub(t0).Milliseconds(), "acked", ack != nil)
	}
	return jsonResponse(202, body), attrs
}

// sendCommand checks the caller may send intent, records it in the audit log
// (taking a rate-limit slot) and publishes it to the Pi. On failure it
// returns the response to send instead, and nothing reached the door. The
// app, voice keys and Google Home all send commands through here.
func (h *Handler) sendCommand(ctx context.Context, c *Caller, intent, ip string, apiAt time.Time, log *slog.Logger) (CommandRecord, *response, []any) {
	return h.sendCommandOpts(ctx, c, intent, ip, apiAt, false, log)
}

// sendCommandOpts is sendCommand with the app's motion confirmation.
func (h *Handler) sendCommandOpts(ctx context.Context, c *Caller, intent, ip string, apiAt time.Time, confirmMotion bool, log *slog.Logger) (CommandRecord, *response, []any) {
	now := h.now()
	rec := CommandRecord{
		ID:      h.newID(),
		Door:    h.Cfg.Door,
		Intent:  intent,
		TokenID: c.ID,
		Actor:   c.Name,
		Owner:   c.Owner,
		Source:  c.Source,
		IP:      ip,
		APIAt:   apiAt,
	}
	attrs := []any{"command_id", rec.ID, "intent", intent}

	if !c.Allows(intent) {
		rec.Outcome, rec.Detail = OutcomeForbidden, "scope "+c.Scope
		h.auditOnly(ctx, rec, log)
		speech := "This phone isn't allowed to do that."
		if c.Scope == "close-only" {
			speech = "This phone can only close the garage."
		}
		r := spokenError(403, "forbidden", fmt.Sprintf("you can't %s the door", intent), speech)
		return rec, &r, attrs
	}

	// Stop is never rate limited: it can only stop a moving door (the Pi
	// ignores it otherwise), and it must work right after an open or close.
	var limit *Limit
	if intent != "stop" {
		limit = &Limit{Door: h.Cfg.Door, Now: now, Cooldown: h.Cfg.Cooldown, HourlyMax: h.Cfg.HourlyMax}
	}

	// Record the command (taking a rate-limit slot) before it is sent, so
	// nothing reaches the door without an audit entry.
	rec.Outcome = OutcomeSent
	rec.IssuedAt = h.now()
	t0 := h.now()
	err := h.Store.StartCommand(ctx, rec, limit)
	attrs = append(attrs, "store_ms", h.now().Sub(t0).Milliseconds())
	var lim *LimitError
	if errors.As(err, &lim) {
		rec.Outcome, rec.Detail = OutcomeRateLimited, lim.Rule
		h.auditOnly(ctx, rec, log)
		r := spokenError(429, "rate_limited", limitMessage(lim), limitSpeech(lim))
		r.Headers["Retry-After"] = strconv.Itoa(retrySeconds(lim.RetryAfter))
		return rec, &r, append(attrs, "limit", lim.Rule)
	}
	if err != nil {
		log.Error("audit write failed", "err", err, "command_id", rec.ID)
		r := errorResponse(502, "store_error", "couldn't record the command; nothing was sent")
		return rec, &r, attrs
	}

	payload, _ := json.Marshal(commandMessage{
		ID:       rec.ID,
		Intent:   intent,
		IssuedAt: unixSeconds(rec.IssuedAt),
		TTL:      h.Cfg.CommandTTL,
		Source:   rec.Source,
		APIAt:    apiAtSeconds(rec.APIAt),

		ConfirmMotion: confirmMotion,
	})
	t0 = h.now()
	err = h.Door.Publish(ctx, h.Cfg.TopicPrefix+"/commands", payload)
	publishedAt := h.now()
	attrs = append(attrs, "publish_ms", publishedAt.Sub(t0).Milliseconds())
	outcome := OutcomeSent
	if err != nil {
		outcome = OutcomePublishFailed
		log.Error("publish failed", "err", err, "command_id", rec.ID)
	}

	// Bookkeeping after the publish, so it doesn't slow the door down.
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := h.Store.SetOutcome(ctx, rec.ID, outcome, publishedAt); err != nil {
			log.Error("audit update failed", "err", err, "command_id", rec.ID)
		}
	})
	wg.Go(func() { h.touch(ctx, c, now, log) })
	wg.Wait()

	if err != nil {
		r := errorResponse(502, "publish_failed", "couldn't reach the door's message broker; nothing was sent")
		return rec, &r, attrs
	}
	return rec, nil, attrs
}

// waitForAck looks for the Pi's ack every AckPoll, for up to wait. It
// counts tries rather than reading the clock, so tests run instantly.
func (h *Handler) waitForAck(ctx context.Context, id string, wait time.Duration) *Ack {
	if wait <= 0 || h.Cfg.AckPoll <= 0 {
		return nil
	}
	tries := int((wait + h.Cfg.AckPoll - 1) / h.Cfg.AckPoll) // at least the whole wait
	for range tries {
		if err := h.sleep(ctx, h.Cfg.AckPoll); err != nil {
			return nil
		}
		if _, ack, err := h.Store.GetCommand(ctx, id); err == nil && ack != nil {
			return ack
		}
	}
	return nil
}

func (h *Handler) sleep(ctx context.Context, d time.Duration) error {
	if h.Sleep != nil {
		return h.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func parseCommandRequest(req events.APIGatewayV2HTTPRequest) (commandRequest, string) {
	var cr commandRequest
	body := []byte(req.Body)
	if req.IsBase64Encoded {
		var err error
		if body, err = base64.StdEncoding.DecodeString(req.Body); err != nil {
			return cr, "body isn't valid base64"
		}
	}
	if len(body) > 1024 {
		return cr, "body too big"
	}
	if err := json.Unmarshal(body, &cr); err != nil {
		return cr, `body must be JSON like {"intent": "open"}`
	}
	if !intents[cr.Intent] {
		return cr, "intent must be open, close, stop or press"
	}
	return cr, ""
}

// auditOnly records a command that was not sent. A failure here is logged,
// not returned: the caller is refused either way.
func (h *Handler) auditOnly(ctx context.Context, rec CommandRecord, log *slog.Logger) {
	if err := h.Store.StartCommand(ctx, rec, nil); err != nil {
		log.Error("audit write failed", "err", err, "command_id", rec.ID, "outcome", rec.Outcome)
	}
}

func limitSpeech(e *LimitError) string {
	if e.Rule == "hourly" {
		return "The garage has been used a lot this hour. Try again later."
	}
	return "The garage was just used. Try again in a few seconds."
}

func limitMessage(e *LimitError) string {
	if e.Rule == "hourly" {
		return "too many commands this hour; try again later"
	}
	return "one command every few seconds; try again in a moment"
}

func retrySeconds(d time.Duration) int {
	return max(1, int(math.Ceil(d.Seconds())))
}

// -- GET /doors/{door}/status --------------------------------------------------------

type shadowDoc struct {
	State struct {
		Reported *reportedState `json:"reported"`
	} `json:"state"`
}

// reportedState is what the Pi last reported (docs/iot.md).
type reportedState struct {
	State      string          `json:"state"`
	StateSince float64         `json:"state_since"`
	Source     string          `json:"source"`
	Reason     string          `json:"reason"`
	Fault      string          `json:"fault"`
	Reeds      json.RawMessage `json:"reeds"`
	ReportedAt float64         `json:"reported_at"`
	// Session 11: remote close paused after a reversal, and the Pi's health.
	ClosePaused bool           `json:"close_paused"`
	Health      map[string]any `json:"health"`
	// Session 14: where the app finds the Pi on home Wi-Fi (lan.py).
	Lan *reportedLan `json:"lan"`
}

// reportedLan is the shadow's lan section.
type reportedLan struct {
	IP          string         `json:"ip"`
	Port        int            `json:"port"`
	Fingerprint string         `json:"fingerprint"`
	Host        string         `json:"host"`
	ACL         map[string]any `json:"acl"`
	Queued      int            `json:"queued"`
}

// readDoor returns the Pi's last report and whether it's recent enough to
// count as online. On failure it returns the response to send instead.
func (h *Handler) readDoor(ctx context.Context, log *slog.Logger) (*reportedState, bool, *response) {
	raw, err := h.Door.Shadow(ctx)
	if errors.Is(err, ErrNoShadow) {
		return nil, false, refuse(503, "no_state", "the door hasn't reported its state yet")
	}
	if err != nil {
		log.Error("shadow read failed", "err", err)
		return nil, false, refuse(502, "shadow_error", "couldn't read the door's state; try again")
	}
	var doc shadowDoc
	if err := json.Unmarshal(raw, &doc); err != nil || doc.State.Reported == nil || doc.State.Reported.State == "" {
		return nil, false, refuse(503, "no_state", "the door hasn't reported its state yet")
	}
	r := doc.State.Reported
	return r, unixSeconds(h.now())-r.ReportedAt <= h.Cfg.StaleAfter.Seconds(), nil
}

func (h *Handler) getStatus(ctx context.Context, c *Caller, log *slog.Logger) response {
	if !c.Allows("status") {
		return errorResponse(403, "forbidden", "you can't read the door's status")
	}
	r, online, fail := h.readDoor(ctx, log)
	if fail != nil {
		return *fail
	}
	// IoT Core says within ~45 s when the Pi's connection drops; the shadow
	// would take two missed heartbeats (11 min). The app needs to know at
	// once, to switch to home Wi-Fi.
	link := "reporting"
	if online && c.Kind == "person" {
		if p, err := h.Store.GetPresence(ctx, h.Cfg.Door); err != nil {
			log.Warn("presence read failed", "err", err)
		} else if p.Event == "disconnected" && p.AtMS > int64(r.ReportedAt*1000) {
			online, link = false, "disconnected"
		}
	}
	now := unixSeconds(h.now())
	age := now - r.ReportedAt
	body := map[string]any{
		"door":         h.Cfg.Door,
		"state":        r.State,
		"state_since":  r.StateSince,
		"for_s":        math.Round(now - r.StateSince),
		"source":       r.Source,
		"reason":       r.Reason,
		"reeds":        r.Reeds,
		"reported_at":  r.ReportedAt,
		"online":       online,
		"report_age_s": math.Round(age),
		"speech":       statusSpeech(r.State, now-r.StateSince, online, age),
		"close_paused": r.ClosePaused,
	}
	if r.ClosePaused && online {
		body["speech"] = body["speech"].(string) + " " + pausedSpeech
	}
	if r.Health != nil {
		body["health"] = r.Health
	}
	if r.Fault != "" {
		body["fault"] = r.Fault
	}
	body["link"] = link
	if r.Lan != nil && c.Kind == "person" && h.LanRPID != "" {
		lan := map[string]any{"ip": r.Lan.IP, "port": r.Lan.Port, "fingerprint": r.Lan.Fingerprint, "host": r.Lan.Host}
		if c.Admin {
			lan["acl"], lan["queued"] = r.Lan.ACL, r.Lan.Queued
		}
		body["lan"] = lan
	}
	return jsonResponse(200, body)
}

// -- GET /doors/{door}/commands/{id} -------------------------------------------------

func (h *Handler) getCommand(ctx context.Context, id string, c *Caller, log *slog.Logger) response {
	if !c.Allows("status") {
		return errorResponse(403, "forbidden", "you can't read commands")
	}
	if !validCommandID(id) {
		return errorResponse(404, "no_command", "no such command")
	}
	rec, ack, err := h.Store.GetCommand(ctx, id)
	if err != nil {
		log.Error("command read failed", "err", err)
		return errorResponse(502, "store_error", "couldn't read the command; try again")
	}
	if rec == nil || rec.Door != h.Cfg.Door {
		return errorResponse(404, "no_command", "no such command")
	}
	if rec.Intent == intentSnapshot {
		return errorResponse(404, "no_command", "that's a snapshot: GET /doors/"+h.Cfg.Door+"/snapshots/"+id)
	}
	if rec.Intent == intentLive {
		return errorResponse(404, "no_command", "that's a live viewing, not a command")
	}
	body := map[string]any{
		"id":      rec.ID,
		"intent":  rec.Intent,
		"status":  rec.Outcome,
		"by":      rec.Actor,
		"api_at":  unixSeconds(rec.APIAt),
		"ack":     nil,
		"timings": nil,
	}
	if !rec.PublishedAt.IsZero() {
		body["published_at"] = unixSeconds(rec.PublishedAt)
	}
	if ack != nil {
		body["ack"] = ack
		// Hops, in ms. api -> pi crosses two clocks (AWS and the Pi's NTP),
		// so it can be off by a few ms.
		timings := map[string]int64{
			"pi_handling_ms": int64(math.Round((ack.DoneAt - ack.ReceivedAt) * 1000)),
		}
		if !rec.APIAt.IsZero() {
			timings["api_to_pi_ms"] = int64(math.Round((ack.ReceivedAt - unixSeconds(rec.APIAt)) * 1000))
		}
		if !rec.PublishedAt.IsZero() {
			timings["api_to_publish_ms"] = rec.PublishedAt.Sub(rec.APIAt).Milliseconds()
		}
		body["timings"] = timings
	}
	return jsonResponse(200, body)
}

// -- POST /doors/{door}/snapshots ----------------------------------------------------

// intentSnapshot marks a snapshot in the audit log, so who looked at the
// garage is logged like who moved the door. The Pi never sees it as an intent.
const intentSnapshot = "snapshot"

// snapshotMessage is what the Pi receives on <prefix>/snapshots; docs/iot.md.
type snapshotMessage struct {
	ID        string  `json:"id"`
	IssuedAt  float64 `json:"issued_at"`
	TTL       int     `json:"ttl"`
	UploadURL string  `json:"upload_url"`
}

// SnapshotKey is where a snapshot lives in the bucket.
func SnapshotKey(door, id string) string {
	return "door-" + door + "/" + id + ".jpg"
}

func (h *Handler) postSnapshot(ctx context.Context, req events.APIGatewayV2HTTPRequest, c *Caller, log *slog.Logger) (response, []any) {
	if !c.Allows("status") {
		return errorResponse(403, "forbidden", "you can't see the garage"), nil
	}
	now := h.now()
	rec := CommandRecord{
		ID:      "s" + h.newID()[1:], // "s-<ms>-<hex>": same shape as a command id
		Door:    h.Cfg.Door,
		Intent:  intentSnapshot,
		TokenID: c.ID,
		Actor:   c.Name,
		Owner:   c.Owner,
		Source:  c.Source,
		IP:      req.RequestContext.HTTP.SourceIP,
		APIAt:   apiTime(req, now),
	}
	attrs := []any{"snapshot_id", rec.ID}

	url, err := h.Photos.UploadURL(ctx, SnapshotKey(h.Cfg.Door, rec.ID), h.Cfg.UploadURLTTL)
	if err != nil {
		log.Error("presign failed", "err", err, "snapshot_id", rec.ID)
		return errorResponse(502, "presign_failed", "couldn't prepare the upload; try again"), attrs
	}

	// Not rate limited like door commands: a photo moves nothing, and the Pi
	// takes one at a time (it answers "busy" to the rest).
	rec.Outcome = OutcomeSent
	rec.IssuedAt = h.now()
	if err := h.Store.StartCommand(ctx, rec, nil); err != nil {
		log.Error("audit write failed", "err", err, "snapshot_id", rec.ID)
		return errorResponse(502, "store_error", "couldn't record the request; nothing was sent"), attrs
	}
	payload, _ := json.Marshal(snapshotMessage{
		ID:        rec.ID,
		IssuedAt:  unixSeconds(rec.IssuedAt),
		TTL:       h.Cfg.CommandTTL,
		UploadURL: url,
	})
	err = h.Door.Publish(ctx, h.Cfg.TopicPrefix+"/snapshots", payload)
	publishedAt := h.now()
	outcome := OutcomeSent
	if err != nil {
		outcome = OutcomePublishFailed
		log.Error("publish failed", "err", err, "snapshot_id", rec.ID)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := h.Store.SetOutcome(ctx, rec.ID, outcome, publishedAt); err != nil {
			log.Error("audit update failed", "err", err, "snapshot_id", rec.ID)
		}
	})
	wg.Go(func() { h.touch(ctx, c, now, log) })
	wg.Wait()
	if err != nil {
		return errorResponse(502, "publish_failed", "couldn't reach the door's message broker"), attrs
	}
	return jsonResponse(202, map[string]any{
		"id":      rec.ID,
		"status":  "pending",
		"message": "the Pi is taking a photo; GET /doors/" + h.Cfg.Door + "/snapshots/" + rec.ID + " in a few seconds",
	}), attrs
}

// -- GET /doors/{door}/snapshots/{id} -------------------------------------------------

func (h *Handler) getSnapshot(ctx context.Context, id string, c *Caller, log *slog.Logger) response {
	if !c.Allows("status") {
		return errorResponse(403, "forbidden", "you can't see the garage")
	}
	if !validCommandID(id) {
		return errorResponse(404, "no_snapshot", "no such snapshot")
	}
	rec, ack, err := h.Store.GetCommand(ctx, id)
	if err != nil {
		log.Error("snapshot read failed", "err", err)
		return errorResponse(502, "store_error", "couldn't read the snapshot; try again")
	}
	if rec == nil || rec.Door != h.Cfg.Door || rec.Intent != intentSnapshot {
		return errorResponse(404, "no_snapshot", "no such snapshot")
	}
	body := map[string]any{"id": rec.ID, "requested_at": unixSeconds(rec.APIAt)}
	switch {
	case ack != nil && ack.OK:
		url, err := h.Photos.ViewURL(ctx, SnapshotKey(h.Cfg.Door, rec.ID), h.Cfg.ViewURLTTL)
		if err != nil {
			log.Error("presign failed", "err", err, "snapshot_id", rec.ID)
			return errorResponse(502, "presign_failed", "couldn't make a link to the photo; try again")
		}
		body["status"] = "ready"
		body["url"] = url
		body["expires_in"] = int(h.Cfg.ViewURLTTL.Seconds())
		body["taken_at"] = ack.DoneAt
		body["bytes"] = ack.Bytes
		body["timings"] = map[string]int64{
			"api_to_pi_ms": int64(math.Round((ack.ReceivedAt - unixSeconds(rec.APIAt)) * 1000)),
			"capture_ms":   ack.CaptureMS,
			"upload_ms":    ack.UploadMS,
		}
	case ack != nil:
		body["status"] = "failed"
		body["code"] = ack.Code
		body["message"] = ack.Message
	case rec.Outcome == OutcomePublishFailed:
		body["status"] = "failed"
		body["code"] = "publish_failed"
		body["message"] = "the request never reached the door's message broker"
	case h.now().Sub(rec.APIAt) > h.Cfg.SnapshotWait:
		body["status"] = "failed"
		body["code"] = "no_reply"
		body["message"] = "the Pi didn't answer; it may be offline"
	default:
		body["status"] = "pending"
	}
	return jsonResponse(200, body)
}

// -- helpers ----------------------------------------------------------------------------

// touch records that a voice key was just used. People have no last_used.
func (h *Handler) touch(ctx context.Context, c *Caller, at time.Time, log *slog.Logger) {
	if c.hash == "" {
		return
	}
	if err := h.Store.TouchToken(ctx, c.hash, at); err != nil {
		log.Warn("token last_used update failed", "err", err)
	}
}

func (h *Handler) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *Handler) newID() string {
	if h.NewID != nil {
		return h.NewID()
	}
	return NewCommandID(h.now())
}

func (h *Handler) logger() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}

// NewCommandID is "c-<unix ms>-<8 random hex>": sortable by time, and within
// the Pi's id rule (1-64 of A-Z a-z 0-9 _ . : -).
func NewCommandID(now time.Time) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("c-%d-%s", now.UnixMilli(), hex.EncodeToString(b[:]))
}

func validCommandID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == ':' || c == '-') {
			return false
		}
	}
	return true
}

// apiTime is when API Gateway got the request (falls back to now).
func apiTime(req events.APIGatewayV2HTTPRequest, now time.Time) time.Time {
	if ms := req.RequestContext.TimeEpoch; ms > 0 {
		return time.UnixMilli(ms)
	}
	return now
}

// unixSeconds is unix time in seconds with millisecond precision.
// apiAtSeconds is t in unix seconds, or 0 (left out of the message) if unset.
func apiAtSeconds(t time.Time) float64 {
	if t.IsZero() {
		return 0
	}
	return math.Round(unixSeconds(t)*1000) / 1000
}

func unixSeconds(t time.Time) float64 {
	return float64(t.UnixMilli()) / 1000
}

func jsonResponse(status int, body any) response {
	b, _ := json.Marshal(body)
	return response{
		StatusCode: status,
		Headers: map[string]string{
			"Content-Type":  "application/json",
			"Cache-Control": "no-store",
			// Also on errors, which CloudFront's header function doesn't
			// touch, and on calls straight to API Gateway: JSON is never a page.
			"X-Content-Type-Options":  "nosniff",
			"Content-Security-Policy": "default-src 'none'; frame-ancestors 'none'",
		},
		Body: string(b),
	}
}

func errorResponse(status int, code, message string) response {
	return spokenError(status, code, message, speechForError(code))
}

// spokenError is an error with its own spoken sentence (speech.go).
func spokenError(status int, code, message, speech string) response {
	return jsonResponse(status, map[string]string{"error": code, "message": message, "speech": speech})
}
