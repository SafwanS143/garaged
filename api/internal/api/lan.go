package api

// Home access (docs/lan.md): the app opens and closes the garage over home
// Wi-Fi when the internet or AWS is down, straight to the Pi (garaged-lan,
// WebRTC with no signalling server). A phone proves who it is there with a
// LAN passkey: its own passkey for the app's origin, made while online.
//
//	POST   /me/lan-keys {id, spki, label}       this phone's LAN passkey (people only)
//	DELETE /me/lan-keys/{id}                    turn home access off on one of my phones
//	DELETE /admin/people/{id}/lan-keys/{key}    an admin removes someone's
//
// The Pi learns who may come in from the allow-list: people (not removed)
// with their status and LAN public keys, published retained on
// <prefix>/config whenever it changes (a key added or removed, a person
// restricted, allowed or removed) and daily by the alerts Lambda, because
// the Pi stops trusting a list it hasn't heard again for 7 days.

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/aws/aws-lambda-go/events"
)

// LanKey is one LAN passkey: the public half only.
type LanKey struct {
	ID      string `json:"id"`   // credential id, base64url
	SPKI    string `json:"spki"` // SubjectPublicKeyInfo DER, base64url
	Label   string `json:"label"`
	AddedAt string `json:"added_at"`
}

// MaxLanKeys is how many phones one person can turn home access on for.
const MaxLanKeys = 5

// ErrTooMany means the person already has MaxLanKeys.
var ErrTooMany = errors.New("too many")

// RetainedPublisher publishes a retained message (the IoT data plane).
type RetainedPublisher interface {
	PublishRetained(ctx context.Context, topic string, payload []byte) error
}

// ACLDoc is the allow-list as the Pi reads it (device/lan/internal/acl).
type ACLDoc struct {
	V           int         `json:"v"`
	Door        string      `json:"door"`
	RPID        string      `json:"rp_id"`
	Origin      string      `json:"origin"`
	PublishedAt float64     `json:"published_at"`
	People      []ACLPerson `json:"people"`
	// The night watch's settings ride along: garaged passes them on.
	Vision *ACLVision `json:"vision,omitempty"`
}

// ACLPerson is one person on it.
type ACLPerson struct {
	Sub    string   `json:"sub"`
	Name   string   `json:"name"`
	Role   string   `json:"role"`
	Status string   `json:"status"`
	Keys   []ACLKey `json:"keys"`
}

// ACLKey is a LAN passkey on it.
type ACLKey struct {
	ID    string `json:"id"`
	SPKI  string `json:"spki"`
	Label string `json:"label"`
}

// BuildACL makes the allow-list: everyone not removed who has a LAN key.
func BuildACL(people []Person, door, rpID string, now time.Time) ACLDoc {
	doc := ACLDoc{V: 1, Door: door, RPID: rpID, Origin: "https://" + rpID, PublishedAt: unixSeconds(now), People: []ACLPerson{}}
	for _, p := range people {
		if p.Status != StatusActive && p.Status != StatusRestricted {
			continue
		}
		if len(p.LanKeys) == 0 {
			continue
		}
		keys := append([]LanKey{}, p.LanKeys...)
		sort.Slice(keys, func(i, j int) bool { return keys[i].AddedAt < keys[j].AddedAt })
		ap := ACLPerson{Sub: p.Sub, Name: p.Name, Role: p.Role, Status: p.Status}
		for _, k := range keys {
			ap.Keys = append(ap.Keys, ACLKey{ID: k.ID, SPKI: k.SPKI, Label: k.Label})
		}
		doc.People = append(doc.People, ap)
	}
	sort.Slice(doc.People, func(i, j int) bool { return doc.People[i].Name < doc.People[j].Name })
	return doc
}

// aclStore is what publishing the list needs.
type aclStore interface {
	ListPeople(ctx context.Context) ([]Person, error)
	GetSettings(ctx context.Context, door string) (Settings, error)
}

// PublishACL builds the allow-list from the people table and publishes it,
// retained, to <prefix>/config. Returns how many people are on it.
func PublishACL(ctx context.Context, store aclStore, pub RetainedPublisher, prefix, door, rpID string, now time.Time) (int, error) {
	people, err := store.ListPeople(ctx)
	if err != nil {
		return 0, fmt.Errorf("people: %w", err)
	}
	doc := BuildACL(people, door, rpID, now)
	// Taking someone's access away never waits for the cat settings: without
	// them the Pi keeps the ones it has.
	if set, err := store.GetSettings(ctx, door); err != nil {
		slog.Default().Warn("allow-list goes out without the night watch's settings", "err", err)
	} else {
		doc.Vision = &ACLVision{Cats: set.CatAlerts, Hours: set.CatHours}
	}
	b, _ := json.Marshal(doc)
	if err := pub.PublishRetained(ctx, prefix+"/config", b); err != nil {
		return 0, fmt.Errorf("publish: %w", err)
	}
	return len(doc.People), nil
}

// publishACL is PublishACL from the API, after a change. A failure is
// logged, not returned: the change itself is done, and the daily publish
// (or the next change) catches the Pi up.
func (h *Handler) publishACL(ctx context.Context, why string, log *slog.Logger) bool {
	pub, ok := h.Door.(RetainedPublisher)
	if !ok || h.LanRPID == "" {
		return false
	}
	n, err := PublishACL(ctx, h.Store, pub, h.Cfg.TopicPrefix, h.Cfg.Door, h.LanRPID, h.now())
	if err != nil {
		log.Error("allow-list publish failed", "err", err, "why", why)
		return false
	}
	log.Info("allow-list published", "people", n, "why", why)
	return true
}

func (h *Handler) lanKeys(ctx context.Context, req events.APIGatewayV2HTTPRequest, c *Caller, log *slog.Logger) (response, []any) {
	if h.LanRPID == "" {
		return errorResponse(404, "no_route", "home access isn't set up"), nil
	}
	if c.Kind != "person" {
		return errorResponse(403, "forbidden", "only someone signed in to the app can turn on home access"), nil
	}
	if req.RouteKey == "DELETE /me/lan-keys/{id}" {
		id := req.PathParameters["id"]
		err := h.Store.RemoveLanKey(ctx, c.ID, id)
		if errors.Is(err, ErrNotFound) {
			return errorResponse(404, "no_key", "home access was already off on that phone"), nil
		}
		if err != nil {
			log.Error("remove lan key failed", "err", err)
			return errorResponse(502, "store_error", "couldn't turn home access off; try again"), nil
		}
		h.auditAdmin(ctx, c, "lan_key.remove", c.ID, shortID(id), log)
		published := h.publishACL(ctx, "key removed", log)
		return jsonResponse(200, map[string]any{"id": id, "status": "removed", "published": published}), []any{"lan_key", shortID(id)}
	}

	var body struct {
		ID    string `json:"id"`
		SPKI  string `json:"spki"`
		Label string `json:"label"`
	}
	if msg := readJSON(req, &body); msg != "" {
		return errorResponse(400, "bad_request", msg), nil
	}
	label, problem := checkLanKey(body.ID, body.SPKI, body.Label)
	if problem != "" {
		return errorResponse(400, "bad_request", problem), nil
	}
	k := LanKey{ID: body.ID, SPKI: body.SPKI, Label: label, AddedAt: h.now().UTC().Format(time.RFC3339)}
	err := h.Store.AddLanKey(ctx, c.ID, k, MaxLanKeys)
	switch {
	case errors.Is(err, ErrTooMany):
		return errorResponse(409, "too_many", fmt.Sprintf("home access is on for %d phones already; turn one off first", MaxLanKeys)), nil
	case errors.Is(err, ErrNotFound):
		return errorResponse(403, "forbidden", "your account can't turn on home access"), nil
	case err != nil:
		log.Error("add lan key failed", "err", err)
		return errorResponse(502, "store_error", "couldn't save this phone's key; try again"), nil
	}
	h.auditAdmin(ctx, c, "lan_key.add", c.ID, label+" "+shortID(k.ID), log)
	published := h.publishACL(ctx, "key added", log)
	h.tellAdmins(ctx, c, Notification{
		Title: "Home access turned on",
		Body:  c.Name + " turned on home access (" + label + "). If that wasn't them, remove it in Settings > People.",
		Tag:   "lan-key-" + shortID(k.ID), URL: "/#/settings",
	}, log)
	return jsonResponse(201, map[string]any{"id": k.ID, "label": label, "added_at": k.AddedAt, "published": published}), []any{"lan_key", shortID(k.ID)}
}

// adminRemoveLanKey is DELETE /admin/people/{id}/lan-keys/{key}.
func (h *Handler) adminRemoveLanKey(ctx context.Context, sub, key string, c *Caller, log *slog.Logger) response {
	if h.LanRPID == "" {
		return errorResponse(404, "no_route", "home access isn't set up")
	}
	err := h.Store.RemoveLanKey(ctx, sub, key)
	if errors.Is(err, ErrNotFound) {
		return errorResponse(404, "no_key", "no such key; it may already be gone")
	}
	if err != nil {
		log.Error("remove lan key failed", "err", err)
		return errorResponse(502, "store_error", "couldn't remove the key; try again")
	}
	h.auditAdmin(ctx, c, "lan_key.remove", sub, shortID(key), log)
	published := h.publishACL(ctx, "key removed by an admin", log)
	return jsonResponse(200, map[string]any{"id": key, "status": "removed", "published": published})
}

// tellAdmins pushes n to the other active admins' phones. Best effort.
func (h *Handler) tellAdmins(ctx context.Context, c *Caller, n Notification, log *slog.Logger) {
	if h.Push == nil {
		return
	}
	subs, err := adminSubs(ctx, h.Store, c.ID)
	if err != nil {
		log.Error("admin phones lookup failed", "err", err)
		return
	}
	if len(subs) == 0 {
		return
	}
	r := sendAll(ctx, h.Push, h.Store, subs, n, PushOptions{TTL: 24 * time.Hour, Urgency: "normal"}, h.now(), log)
	log.Info("admins told", "sent", r.Sent, "failed", r.Failed)
}

// adminSubs are the push subscriptions of active admins, except `except`.
func adminSubs(ctx context.Context, store interface {
	ListPeople(ctx context.Context) ([]Person, error)
	ListPushSubs(ctx context.Context, person string) ([]PushSub, error)
}, except string) ([]PushSub, error) {
	people, err := store.ListPeople(ctx)
	if err != nil {
		return nil, fmt.Errorf("people: %w", err)
	}
	admins := map[string]bool{}
	for _, p := range people {
		admins[p.Sub] = p.Status == StatusActive && p.Role == RoleAdmin && p.Sub != except
	}
	subs, err := store.ListPushSubs(ctx, "")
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

// checkLanKey says what's wrong with a new key, or returns its clean label.
// The key types are the ones garaged-lan can check: ES256 (P-256), RS256
// (2048 bits or more) and Ed25519.
func checkLanKey(id, spki, label string) (string, string) {
	raw, err := base64.RawURLEncoding.DecodeString(id)
	if err != nil || len(raw) < 16 || len(raw) > 255 {
		return "", "id must be the passkey's credential id (base64url, 16-255 bytes)"
	}
	der, err := base64.RawURLEncoding.DecodeString(spki)
	if err != nil || len(der) == 0 || len(der) > 600 {
		return "", "spki must be the passkey's public key (base64url DER)"
	}
	pub, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return "", "spki isn't a public key"
	}
	switch k := pub.(type) {
	case *ecdsa.PublicKey:
		if k.Curve != elliptic.P256() {
			return "", "only P-256 EC keys are supported"
		}
	case *rsa.PublicKey:
		if k.N.BitLen() < 2048 {
			return "", "RSA keys must be at least 2048 bits"
		}
	case ed25519.PublicKey:
	default:
		return "", "unsupported key type"
	}
	label = strings.TrimSpace(label)
	if label == "" {
		label = "phone"
	}
	if len([]rune(label)) > 40 {
		return "", "label must be at most 40 characters"
	}
	for _, r := range label {
		if !unicode.IsPrint(r) {
			return "", "label has characters that can't be shown"
		}
	}
	return label, ""
}

// publicLanKeys is what the app shows of someone's LAN passkeys.
func publicLanKeys(keys []LanKey) []map[string]any {
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{"id": k.ID, "label": k.Label, "added_at": k.AddedAt})
	}
	return out
}

func shortID(id string) string {
	if len(id) > 10 {
		return id[:10]
	}
	return id
}

// -- the readiness probe ----------------------------------------------------------------

// LanProbe is the last time an app on home Wi-Fi checked it could reach the
// Pi directly (as far as the Pi's hello, no passkey), and how long it took.
type LanProbe struct {
	OK   bool    `json:"ok"`
	MS   float64 `json:"ms"`
	AtMS int64   `json:"at_ms"`
	By   string  `json:"by"`
}

// parseProbe reads the X-Lan-Probe header: "ok=1;ms=140".
func parseProbe(v string) (LanProbe, bool) {
	var p LanProbe
	seen := 0
	for _, part := range strings.Split(v, ";") {
		k, val, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch k {
		case "ok":
			p.OK = val == "1"
			seen++
		case "ms":
			ms, err := strconv.ParseFloat(val, 64)
			if err != nil || math.IsNaN(ms) || ms < 0 || ms > 60_000 {
				return p, false
			}
			p.MS = ms
			seen++
		}
	}
	return p, seen == 2
}

// recordProbe stores the probe a person's app sent and emits it as metrics
// (LanProbeOk, LanProbeMs; docs/observability.md).
func (h *Handler) recordProbe(ctx context.Context, headers map[string]string, c *Caller, log *slog.Logger) {
	raw := headers["x-lan-probe"]
	if raw == "" || c.Kind != "person" {
		return
	}
	p, ok := parseProbe(raw)
	if !ok {
		return
	}
	now := h.now()
	p.AtMS, p.By = now.UnixMilli(), c.Name
	if err := h.Store.PutLanProbe(ctx, h.Cfg.Door, p); err != nil {
		log.Error("lan probe store failed", "err", err)
	}
	m := map[string]float64{"LanProbeOk": 0}
	if p.OK {
		m["LanProbeOk"], m["LanProbeMs"] = 1, p.MS
	}
	if h.Metrics != nil {
		h.Metrics(now, m)
	}
}
