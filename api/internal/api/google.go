package api

// Google Home: "Hey Google, close the garage" on Android phones and Google
// speakers. Google calls one fulfillment URL with four intents (SYNC, QUERY,
// EXECUTE, DISCONNECT); docs/google-home.md has the setup.
//
// Account linking is OAuth with Cognito as the server, through its own app
// client. Google's access tokens are accepted only here, never on the app's
// routes, and the app's tokens never here. Each request is checked against
// the people table like any other, so Restrict and Remove apply at once.
//
// Each person may set a PIN. With one, Google asks for it out loud before
// opening (never for closing); five wrong PINs lock opening by voice for 15
// minutes. Without one, opening needs no PIN: the owner's choice for a
// private integration, since Google's speakers are inside the house and a
// spoken PIN is heard by whoever is in the room. (Google requires the PIN
// only for a published integration.)

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

// PIN rules.
const (
	pinIterations = 20000 // PBKDF2-SHA256; the lockout is the real protection for a short PIN
	maxPINFails   = 5
	pinLockout    = 15 * time.Minute
)

// Google's intent names, device type and trait.
const (
	googleSync       = "action.devices.SYNC"
	googleQuery      = "action.devices.QUERY"
	googleExecute    = "action.devices.EXECUTE"
	googleDisconnect = "action.devices.DISCONNECT"
	googleOpenClose  = "action.devices.commands.OpenClose"
)

type googleRequest struct {
	RequestID string `json:"requestId"`
	Inputs    []struct {
		Intent  string          `json:"intent"`
		Payload json.RawMessage `json:"payload"`
	} `json:"inputs"`
}

type googleDeviceRef struct {
	ID string `json:"id"`
}

type googleExecPayload struct {
	Commands []struct {
		Devices   []googleDeviceRef `json:"devices"`
		Execution []struct {
			Command string `json:"command"`
			Params  struct {
				OpenPercent *float64 `json:"openPercent"`
			} `json:"params"`
			Challenge *struct {
				Pin string `json:"pin"`
			} `json:"challenge"`
		} `json:"execution"`
	} `json:"commands"`
}

type googleQueryPayload struct {
	Devices []googleDeviceRef `json:"devices"`
}

// googleResult is one entry of an EXECUTE response.
type googleResult struct {
	IDs             []string          `json:"ids"`
	Status          string            `json:"status"` // SUCCESS, PENDING, OFFLINE, ERROR
	States          map[string]any    `json:"states,omitempty"`
	ErrorCode       string            `json:"errorCode,omitempty"`
	ChallengeNeeded map[string]string `json:"challengeNeeded,omitempty"`
	DebugString     string            `json:"debugString,omitempty"`
}

func (h *Handler) googleDeviceID() string { return "door-" + h.Cfg.Door }

// googleFulfillment serves POST /google/fulfillment.
func (h *Handler) googleFulfillment(ctx context.Context, req events.APIGatewayV2HTTPRequest, log *slog.Logger) (response, []any) {
	c, p, refused := h.googleCaller(ctx, req.Headers, log)
	if refused != nil {
		return *refused, nil
	}
	attrs := []any{"caller", "google", "person", p.Sub}

	body := []byte(req.Body)
	if req.IsBase64Encoded {
		var err error
		if body, err = base64.StdEncoding.DecodeString(req.Body); err != nil {
			return errorResponse(400, "bad_request", "body isn't valid base64"), attrs
		}
	}
	var gr googleRequest
	if len(body) > 16*1024 || json.Unmarshal(body, &gr) != nil || len(gr.Inputs) == 0 {
		return errorResponse(400, "bad_request", "not a Google smart home request"), attrs
	}
	in := gr.Inputs[0]
	attrs = append(attrs, "intent", in.Intent)

	var payload any
	switch in.Intent {
	case googleSync:
		payload = h.googleSyncPayload(p)
	case googleQuery:
		var q googleQueryPayload
		_ = json.Unmarshal(in.Payload, &q)
		payload = h.googleQueryPayload(ctx, q, p, log)
	case googleExecute:
		var e googleExecPayload
		if json.Unmarshal(in.Payload, &e) != nil {
			return errorResponse(400, "bad_request", "bad EXECUTE payload"), attrs
		}
		var more []any
		payload, more = h.googleExecutePayload(ctx, e, c, p, req, log)
		attrs = append(attrs, more...)
	case googleDisconnect:
		h.auditAdmin(ctx, c, "google.unlink", p.Sub, p.Name, log)
		return jsonResponse(200, map[string]any{}), attrs
	default:
		payload = map[string]any{"errorCode": "notSupported"}
	}
	return jsonResponse(200, map[string]any{"requestId": gr.RequestID, "payload": payload}), attrs
}

// googleCaller checks Google's access token (from the Google client only)
// and the person behind it. A refusal is a 401, which tells Google to
// refresh the token; a removed person's refresh fails too (Cognito has
// disabled them), so Google unlinks.
func (h *Handler) googleCaller(ctx context.Context, headers map[string]string, log *slog.Logger) (*Caller, *Person, *response) {
	raw, ok := bearer(headers)
	if !ok || len(raw) > 8192 || strings.HasPrefix(raw, tokenPrefix) {
		return nil, nil, refuse(401, "unauthorized", "send Google's access token")
	}
	claims, err := h.Google.Verify(ctx, raw)
	if errors.Is(err, ErrBadJWT) {
		return nil, nil, refuse(401, "unauthorized", "invalid or expired token")
	}
	if err != nil {
		log.Error("google token check failed", "err", err)
		return nil, nil, refuse(502, "auth_error", "couldn't check the token; try again")
	}
	p, err := h.Store.LookupPerson(ctx, claims.Sub)
	if err != nil {
		log.Error("person lookup failed", "err", err)
		return nil, nil, refuse(502, "store_error", "couldn't check the account; try again")
	}
	if p == nil || p.Status == StatusRemoved {
		return nil, nil, refuse(401, "unauthorized", "this account no longer has access")
	}
	shown := p.Name
	if h.Cfg.GoogleShownAs != "" {
		shown = h.Cfg.GoogleShownAs
	}
	return &Caller{
		Kind: "person", ID: p.Sub, Name: p.Name, Owner: p.Name, Scope: "operate",
		Source: "google (" + shown + ")",
	}, p, nil
}

// -- SYNC -----------------------------------------------------------------------------

func (h *Handler) googleSyncPayload(p *Person) map[string]any {
	return map[string]any{
		"agentUserId": p.Sub,
		"devices": []map[string]any{{
			"id":     h.googleDeviceID(),
			"type":   "action.devices.types.GARAGE",
			"traits": []string{"action.devices.traits.OpenClose"},
			"name": map[string]any{
				"name":         "Garage door",
				"nicknames":    []string{"Garage"},
				"defaultNames": []string{"garaged"},
			},
			// No Report State yet: Google asks (QUERY) when someone asks.
			"willReportState": false,
			// The opener only goes all the way open or all the way closed.
			"attributes": map[string]any{"discreteOnlyOpenClose": true},
			"deviceInfo": map[string]any{"manufacturer": "garaged", "model": "Raspberry Pi relay"},
		}},
	}
}

// -- QUERY ----------------------------------------------------------------------------

func (h *Handler) googleQueryPayload(ctx context.Context, q googleQueryPayload, p *Person, log *slog.Logger) map[string]any {
	devices := map[string]any{}
	for _, d := range q.Devices {
		if d.ID != h.googleDeviceID() {
			devices[d.ID] = map[string]any{"online": false, "status": "ERROR", "errorCode": "deviceNotFound"}
			continue
		}
		if p.Status == StatusRestricted {
			devices[d.ID] = map[string]any{"online": true, "status": "ERROR", "errorCode": "securityRestriction"}
			continue
		}
		r, online, fail := h.readDoor(ctx, log)
		switch {
		case fail != nil && fail.StatusCode == 503:
			devices[d.ID] = map[string]any{"online": false, "status": "OFFLINE", "errorCode": "deviceOffline"}
		case fail != nil:
			devices[d.ID] = map[string]any{"online": true, "status": "ERROR", "errorCode": "transientError"}
		case !online:
			devices[d.ID] = map[string]any{"online": false, "status": "OFFLINE", "errorCode": "deviceOffline"}
		default:
			devices[d.ID] = googleState(r.State)
		}
	}
	return map[string]any{"devices": devices}
}

// googleState maps the Pi's door state to OpenClose. There's no sensor
// mid-travel, so a moving or part-way door is "50".
func googleState(state string) map[string]any {
	s := map[string]any{"online": true, "status": "SUCCESS"}
	switch state {
	case "CLOSED":
		s["openPercent"] = 0
	case "OPEN":
		s["openPercent"] = 100
	case "OPENING":
		s["openPercent"], s["targetOpenPercent"] = 50, 100
	case "CLOSING":
		s["openPercent"], s["targetOpenPercent"] = 50, 0
	case "FAULT":
		s["status"], s["errorCode"] = "ERROR", "hardError"
	default: // PARTIAL, UNKNOWN
		s["openPercent"] = 50
	}
	return s
}

// -- EXECUTE --------------------------------------------------------------------------

func (h *Handler) googleExecutePayload(ctx context.Context, e googleExecPayload, c *Caller, p *Person, req events.APIGatewayV2HTTPRequest, log *slog.Logger) (map[string]any, []any) {
	var results []googleResult
	var attrs []any
	acted := false
	for _, cmd := range e.Commands {
		var door, others []string
		for _, d := range cmd.Devices {
			if d.ID == h.googleDeviceID() {
				door = append(door, d.ID)
			} else {
				others = append(others, d.ID)
			}
		}
		if len(others) > 0 {
			results = append(results, googleResult{IDs: others, Status: "ERROR", ErrorCode: "deviceNotFound"})
		}
		if len(door) == 0 {
			continue
		}
		// One door action per request: a second would only hit the cooldown.
		if acted || len(cmd.Execution) == 0 {
			results = append(results, googleResult{IDs: door[:1], Status: "ERROR", ErrorCode: "deviceBusy"})
			continue
		}
		acted = true
		ex := cmd.Execution[0]
		pin := ""
		if ex.Challenge != nil {
			pin = ex.Challenge.Pin
		}
		r, more := h.googleOpenClose(ctx, ex.Command, ex.Params.OpenPercent, pin, c, p, req, log)
		r.IDs = door[:1]
		results = append(results, r)
		attrs = append(attrs, more...)
	}
	return map[string]any{"commands": results}, attrs
}

// googleOpenClose runs one OpenClose command on the door.
func (h *Handler) googleOpenClose(ctx context.Context, command string, openPercent *float64, pin string, c *Caller, p *Person, req events.APIGatewayV2HTTPRequest, log *slog.Logger) (googleResult, []any) {
	fail := func(code, debug string) googleResult {
		return googleResult{Status: "ERROR", ErrorCode: code, DebugString: debug}
	}
	if command != googleOpenClose || openPercent == nil {
		return fail("functionNotSupported", "only OpenClose is supported"), nil
	}
	var intent string
	switch *openPercent {
	case 100:
		intent = "open"
	case 0:
		intent = "close"
	default:
		return fail("discreteOnlyOpenClose", "the door only opens or closes fully"), nil
	}
	attrs := []any{"google_intent", intent}

	if p.Status == StatusRestricted {
		return fail("securityRestriction", "this person's garage access is paused"), attrs
	}
	if intent == "open" {
		if r, ok := h.checkPIN(ctx, p, pin, log); !ok {
			return r, append(attrs, "pin", r.ErrorCode+"/"+r.ChallengeNeeded["type"])
		}
	}

	// Don't send to a Pi that isn't there: Google says it's unavailable.
	_, online, failed := h.readDoor(ctx, log)
	if failed != nil && failed.StatusCode != 503 {
		return fail("transientError", "couldn't read the door's state"), attrs
	}
	if failed != nil || !online {
		return googleResult{Status: "OFFLINE", ErrorCode: "deviceOffline"}, attrs
	}

	rec, refused, more := h.sendCommand(ctx, c, intent, req.RequestContext.HTTP.SourceIP, apiTime(req, h.now()), log)
	attrs = append(attrs, more...)
	if refused != nil {
		if refused.StatusCode == 429 {
			return fail("deviceBusy", "rate limited"), attrs
		}
		return fail("transientError", "the command wasn't sent"), attrs
	}
	t0 := h.now()
	ack := h.waitForAck(ctx, rec.ID, h.Cfg.GoogleAckWait)
	attrs = append(attrs, "ack_wait_ms", h.now().Sub(t0).Milliseconds(), "acked", ack != nil)
	return googleAckResult(intent, ack), attrs
}

// googleAckResult turns the Pi's ack into what Google says.
func googleAckResult(intent string, ack *Ack) googleResult {
	target := 0
	if intent == "open" {
		target = 100
	}
	if ack == nil {
		// Sent, but no answer in time: Google treats it as under way.
		return googleResult{Status: "PENDING", States: map[string]any{"online": true}}
	}
	fail := func(code string) googleResult {
		return googleResult{Status: "ERROR", ErrorCode: code, DebugString: ack.Message}
	}
	switch ack.Code {
	case "pressed":
		// The door takes ~13 s; it's on its way.
		return googleResult{Status: "PENDING", States: map[string]any{"online": true, "openPercent": 50, "targetOpenPercent": target}}
	case "noop":
		if intent == "open" {
			return fail("alreadyOpen")
		}
		return fail("alreadyClosed")
	case "refused":
		switch ack.State {
		case "OPENING", "CLOSING":
			return fail("deviceBusy")
		case "PARTIAL":
			return fail("actionNotAvailable") // the app shows the camera and a confirm first
		case "FAULT":
			return fail("hardError")
		case "UNKNOWN":
			return fail("transientError")
		}
		return fail("deviceBusy") // pressed moments ago
	case "paused":
		// The door reversed on its way down: someone has to look first
		// (the app's camera or the garage; the app can still close it).
		return fail("obstructionDetected")
	case "moving":
		// Google only sends open and close, which the Pi never checks with
		// the camera, but answer sensibly if that ever changes.
		return fail("deviceBusy")
	case "no_camera":
		return fail("transientError")
	}
	return fail("transientError") // expired, future, invalid
}

// -- PIN ------------------------------------------------------------------------------

// checkPIN is Google's secondary user verification for opening. It returns
// ok (always, for a person without a PIN), or the result that asks for the
// PIN (again) or refuses.
func (h *Handler) checkPIN(ctx context.Context, p *Person, pin string, log *slog.Logger) (googleResult, bool) {
	now := h.now()
	if p.GooglePIN == "" {
		return googleResult{}, true
	}
	if p.PINFails >= maxPINFails && now.Sub(p.PINFailAt) < pinLockout {
		return googleResult{Status: "ERROR", ErrorCode: "tooManyFailedAttempts"}, false
	}
	if pin == "" {
		return googleResult{Status: "ERROR", ErrorCode: "challengeNeeded",
			ChallengeNeeded: map[string]string{"type": "pinNeeded"}}, false
	}
	if CheckPIN(p.GooglePIN, pin) {
		if p.PINFails > 0 {
			if err := h.Store.SetPINFailures(ctx, p.Sub, 0, now); err != nil {
				log.Error("pin reset failed", "err", err)
			}
		}
		return googleResult{}, true
	}
	// A wrong PIN. Failures more than the lockout apart start a new count.
	fails := p.PINFails + 1
	if now.Sub(p.PINFailAt) >= pinLockout {
		fails = 1
	}
	if err := h.Store.SetPINFailures(ctx, p.Sub, fails, now); err != nil {
		log.Error("pin failure not recorded", "err", err)
	}
	log.Warn("wrong google pin", "person", p.Sub, "fails", fails)
	if fails >= maxPINFails {
		return googleResult{Status: "ERROR", ErrorCode: "tooManyFailedAttempts"}, false
	}
	return googleResult{Status: "ERROR", ErrorCode: "challengeNeeded",
		ChallengeNeeded: map[string]string{"type": "challengeFailedPinNeeded"}}, false
}

// HashPIN returns a salted PBKDF2-SHA256 hash of pin:
// "pbkdf2-sha256$<iterations>$<salt>$<hash>".
func HashPIN(pin string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	sum, err := pbkdf2.Key(sha256.New, pin, salt, pinIterations, 32)
	if err != nil {
		return "", err
	}
	b := base64.RawStdEncoding
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pinIterations, b.EncodeToString(salt), b.EncodeToString(sum)), nil
}

// CheckPIN reports whether pin matches a hash from HashPIN.
func CheckPIN(encoded, pin string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	b := base64.RawStdEncoding
	salt, err1 := b.DecodeString(parts[2])
	want, err2 := b.DecodeString(parts[3])
	// A full-length hash only: a shorter one is a prefix of the real one.
	if err != nil || err1 != nil || err2 != nil || iter < 1000 || iter > 1_000_000 || len(salt) < 16 || len(want) != 32 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, pin, salt, iter, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// pinProblem says what's wrong with a new PIN, or "" if it's fine: 4 to 8
// digits, not all the same digit and not a straight run like 1234 or 9876.
func pinProblem(pin string) string {
	if len(pin) < 4 || len(pin) > 8 {
		return "the PIN must be 4 to 8 digits"
	}
	for _, r := range pin {
		if r < '0' || r > '9' {
			return "the PIN must be digits only"
		}
	}
	same, up, down := true, true, true
	for i := 1; i < len(pin); i++ {
		d := int(pin[i]) - int(pin[i-1])
		same = same && d == 0
		up = up && d == 1
		down = down && d == -1
	}
	if same || up || down {
		return "that PIN is too easy to guess"
	}
	return ""
}

// -- PUT|DELETE /me/google-pin -----------------------------------------------------------

// putGooglePIN sets (or with DELETE removes) the caller's own Google Home
// PIN. People only: a voice key has no PIN.
func (h *Handler) putGooglePIN(ctx context.Context, req events.APIGatewayV2HTTPRequest, c *Caller, log *slog.Logger) response {
	if c.Kind != "person" {
		return errorResponse(403, "forbidden", "only a signed-in person can set a PIN")
	}
	encoded, action := "", "google_pin.remove"
	if req.RouteKey == "PUT /me/google-pin" {
		var body struct {
			PIN string `json:"pin"`
		}
		if msg := readStrictJSON(req, &body); msg != "" {
			return errorResponse(400, "bad_request", msg)
		}
		if msg := pinProblem(body.PIN); msg != "" {
			return errorResponse(400, "bad_pin", msg)
		}
		var err error
		if encoded, err = HashPIN(body.PIN); err != nil {
			log.Error("pin hash failed", "err", err)
			return errorResponse(500, "internal", "couldn't save the PIN; try again")
		}
		action = "google_pin.set"
	}
	if err := h.Store.SetGooglePIN(ctx, c.ID, encoded, h.now()); err != nil {
		log.Error("pin save failed", "err", err)
		return errorResponse(502, "store_error", "couldn't save the PIN; try again")
	}
	h.auditAdmin(ctx, c, action, c.ID, c.Name, log)
	return jsonResponse(200, map[string]any{"google_pin": encoded != ""})
}
