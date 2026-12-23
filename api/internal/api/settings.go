package api

// The door's alert settings.
//
//	GET /doors/{door}/settings   anyone signed in to the app
//	PUT /doors/{door}/settings   admins only: {"open_alert_min": 60, "open_reminder_min": 30}
//
// Voice keys get 403 on both. Changing a setting never touches the door, and
// the open-too-long check reads them fresh on every run, so a change applies
// at once, even to a door that's already open.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/aws/aws-lambda-go/events"
)

// Settings are one door's alert settings.
type Settings struct {
	OpenAlertMin    int    `json:"open_alert_min"`    // alert once the door has been open this long
	OpenReminderMin int    `json:"open_reminder_min"` // then remind this often; 0 = never
	CatAlerts       bool   `json:"cat_alerts"`        // the Pi's night watch (cats.go)
	CatHours        string `json:"cat_hours"`         // when it watches, garage time
	CatCooldownMin  int    `json:"cat_cooldown_min"`  // at most one notification per this long
	UpdatedAt       string `json:"updated_at,omitempty"`
	UpdatedBy       string `json:"updated_by,omitempty"`
}

// DefaultSettings apply until an admin changes them.
var DefaultSettings = Settings{
	OpenAlertMin: 90, OpenReminderMin: 60,
	CatAlerts: true, CatHours: "02:00-04:00", CatCooldownMin: 30,
}

// The ranges the app's steppers follow. The alert's lower bound is
// Config.AlertFloorMin: normally 15, lowered only to test the alert.
const (
	MaxOpenAlertMin    = 720
	MinOpenReminderMin = 15
	MaxOpenReminderMin = 240
)

// SettingsChange is a PUT body: nil fields stay as they are.
type SettingsChange struct {
	OpenAlertMin    *int    `json:"open_alert_min"`
	OpenReminderMin *int    `json:"open_reminder_min"`
	CatAlerts       *bool   `json:"cat_alerts"`
	CatHours        *string `json:"cat_hours"`
	CatCooldownMin  *int    `json:"cat_cooldown_min"`
}

// forThePi: the change has something the night watch must be told.
func (c SettingsChange) forThePi() bool { return c.CatAlerts != nil || c.CatHours != nil }

// Apply returns s with the change made.
func (c SettingsChange) Apply(s Settings) Settings {
	if c.OpenAlertMin != nil {
		s.OpenAlertMin = *c.OpenAlertMin
	}
	if c.OpenReminderMin != nil {
		s.OpenReminderMin = *c.OpenReminderMin
	}
	if c.CatAlerts != nil {
		s.CatAlerts = *c.CatAlerts
	}
	if c.CatHours != nil {
		s.CatHours = *c.CatHours
	}
	if c.CatCooldownMin != nil {
		s.CatCooldownMin = *c.CatCooldownMin
	}
	return s
}

// validate returns what's wrong with the change, or "".
func (c SettingsChange) validate(alertFloor int) string {
	if c == (SettingsChange{}) {
		return "send at least one setting to change"
	}
	if v := c.OpenAlertMin; v != nil && (*v < alertFloor || *v > MaxOpenAlertMin) {
		return fmt.Sprintf("open_alert_min must be %d-%d minutes", alertFloor, MaxOpenAlertMin)
	}
	if v := c.OpenReminderMin; v != nil && *v != 0 && (*v < MinOpenReminderMin || *v > MaxOpenReminderMin) {
		return fmt.Sprintf("open_reminder_min must be 0 (off) or %d-%d minutes", MinOpenReminderMin, MaxOpenReminderMin)
	}
	if v := c.CatHours; v != nil && !validCatHours(*v) {
		return `cat_hours must be like "02:00-04:00", with two different times`
	}
	if v := c.CatCooldownMin; v != nil && (*v < MinCatCooldownMin || *v > MaxCatCooldownMin) {
		return fmt.Sprintf("cat_cooldown_min must be %d-%d minutes", MinCatCooldownMin, MaxCatCooldownMin)
	}
	return ""
}

// describe is the audit detail: each changed value, old -> new.
func describeChange(old, cur Settings) string {
	var parts []string
	if old.OpenAlertMin != cur.OpenAlertMin {
		parts = append(parts, fmt.Sprintf("open_alert_min %d -> %d", old.OpenAlertMin, cur.OpenAlertMin))
	}
	if old.OpenReminderMin != cur.OpenReminderMin {
		parts = append(parts, fmt.Sprintf("open_reminder_min %d -> %d", old.OpenReminderMin, cur.OpenReminderMin))
	}
	if old.CatAlerts != cur.CatAlerts {
		parts = append(parts, fmt.Sprintf("cat_alerts %t -> %t", old.CatAlerts, cur.CatAlerts))
	}
	if old.CatHours != cur.CatHours {
		parts = append(parts, fmt.Sprintf("cat_hours %s -> %s", old.CatHours, cur.CatHours))
	}
	if old.CatCooldownMin != cur.CatCooldownMin {
		parts = append(parts, fmt.Sprintf("cat_cooldown_min %d -> %d", old.CatCooldownMin, cur.CatCooldownMin))
	}
	return strings.Join(parts, "; ")
}

func (h *Handler) alertFloor() int {
	if h.Cfg.AlertFloorMin > 0 {
		return h.Cfg.AlertFloorMin
	}
	return 15
}

func (h *Handler) settingsBody(s Settings) map[string]any {
	return map[string]any{
		"door":              h.Cfg.Door,
		"open_alert_min":    s.OpenAlertMin,
		"open_reminder_min": s.OpenReminderMin,
		"cat_alerts":        s.CatAlerts,
		"cat_hours":         s.CatHours,
		"cat_cooldown_min":  s.CatCooldownMin,
		"updated_at":        s.UpdatedAt,
		"updated_by":        s.UpdatedBy,
		"limits": map[string]any{
			"open_alert_min":    map[string]int{"min": h.alertFloor(), "max": MaxOpenAlertMin},
			"open_reminder_min": map[string]int{"min": MinOpenReminderMin, "max": MaxOpenReminderMin, "off": 0},
			"cat_cooldown_min":  map[string]int{"min": MinCatCooldownMin, "max": MaxCatCooldownMin},
		},
	}
}

func (h *Handler) getSettings(ctx context.Context, c *Caller, log *slog.Logger) response {
	if c.Kind != "person" {
		return errorResponse(403, "forbidden", "settings are only in the app")
	}
	s, err := h.Store.GetSettings(ctx, h.Cfg.Door)
	if err != nil {
		log.Error("settings read failed", "err", err)
		return errorResponse(502, "store_error", "couldn't read the settings; try again")
	}
	body := h.settingsBody(s)
	// Device health's "Home access" line: the last readiness probe (lan.go).
	if c.Admin && h.LanRPID != "" {
		if p, err := h.Store.GetLanProbe(ctx, h.Cfg.Door); err != nil {
			log.Warn("lan probe read failed", "err", err)
		} else if p != nil {
			body["lan_probe"] = p
		}
	}
	return jsonResponse(200, body)
}

func (h *Handler) putSettings(ctx context.Context, req events.APIGatewayV2HTTPRequest, c *Caller, log *slog.Logger) (response, []any) {
	// The app hides the page from family, but this is the check that matters.
	if c.Kind != "person" || !c.Admin {
		return errorResponse(403, "forbidden", "only an admin can change the settings"), nil
	}
	var change SettingsChange
	if msg := readStrictJSON(req, &change); msg != "" {
		return errorResponse(400, "bad_request", msg), nil
	}
	if msg := change.validate(h.alertFloor()); msg != "" {
		return errorResponse(400, "bad_request", msg), nil
	}
	old, cur, err := h.Store.UpdateSettings(ctx, h.Cfg.Door, change, c.Name, h.now())
	if err != nil {
		log.Error("settings update failed", "err", err)
		return errorResponse(502, "store_error", "couldn't save the settings; try again"), nil
	}
	detail := describeChange(old, cur)
	if detail != "" {
		h.auditAdmin(ctx, c, "settings.update", "door-"+h.Cfg.Door, detail, log)
	}
	body := h.settingsBody(cur)
	if change.forThePi() {
		// Even if nothing changed: saving again retries a failed send.
		body["sent_to_garage"] = h.publishACL(ctx, "night watch settings", log)
	}
	return jsonResponse(200, body), []any{"change", detail}
}

// readStrictJSON is readJSON that also refuses unknown fields, a wrong type
// (90.5 for minutes, a number for a PIN) and anything after the object.
func readStrictJSON(req events.APIGatewayV2HTTPRequest, v any) string {
	body := []byte(req.Body)
	if req.IsBase64Encoded {
		var err error
		if body, err = base64.StdEncoding.DecodeString(req.Body); err != nil {
			return "body isn't valid base64"
		}
	}
	if len(body) > 2048 {
		return "body too big"
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return "body must be a JSON object with only the fields in docs/api.md"
	}
	if _, err := dec.Token(); err != io.EOF {
		return "body must be one JSON object"
	}
	return ""
}
