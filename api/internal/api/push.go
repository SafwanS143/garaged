package api

// Push notifications: which phones get them, and sending to them.
//
//	GET    /push/key                  the VAPID public key the app subscribes with
//	POST   /push/subscriptions        this phone's PushSubscription.toJSON() -> 201 {id}
//	DELETE /push/subscriptions/{id}   stop pushing to one of your phones
//	POST   /push/test                 a test notification to all your phones
//
// Signed-in people only: a voice key gets 403. Each person's phones are
// stored under their Cognito sub, so nobody can list or remove anyone else's.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

// PushSub is one phone's subscription, as stored.
type PushSub struct {
	Person   string // Cognito sub of whoever subscribed
	ID       string // SubscriptionID(endpoint)
	Endpoint string
	P256dh   string
	Auth     string
	Device   string    // "iPhone", "Android", ...: for the logs and a future list
	SavedAt  time.Time // last saved: the app re-saves it on every start
}

func (p PushSub) subscription() PushSubscription {
	return PushSubscription{Endpoint: p.Endpoint, P256dh: p.P256dh, Auth: p.Auth}
}

// Pusher sends Web Push messages (WebPush; a fake in tests).
type Pusher interface {
	PublicKey(ctx context.Context) (string, error)
	// Send returns a *PushError when the push service refuses.
	Send(ctx context.Context, s PushSubscription, payload []byte, o PushOptions) error
}

// Notification is what the service worker shows (web/public/sw.js).
type Notification struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Tag   string `json:"tag,omitempty"` // a new one with the same tag replaces the old on screen
	URL   string `json:"url,omitempty"` // opened on tap
}

// maxPushSubsPerPerson caps how many phones one person can register.
const maxPushSubsPerPerson = 10

// SubscriptionID names a subscription by its endpoint: the first 32 hex
// characters of its SHA-256. The PWA computes the same (web/src/push.ts).
func SubscriptionID(endpoint string) string {
	sum := sha256.Sum256([]byte(endpoint))
	return hex.EncodeToString(sum[:])[:32]
}

// pushHosts are the push services of the browsers that can install the app.
// The Lambda only ever POSTs to these, so a made-up "endpoint" can't turn it
// into a request forwarder (SSRF).
var pushHosts = []string{
	"push.apple.com",            // Safari, iPhone home-screen apps: web.push.apple.com
	"fcm.googleapis.com",        // Chrome, Samsung Internet
	"push.services.mozilla.com", // Firefox
	"notify.windows.com",        // Edge: *.notify.windows.com
}

func checkPushEndpoint(endpoint string) error {
	if len(endpoint) > 1024 {
		return errors.New("endpoint too long")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Fragment != "" {
		return errors.New("endpoint must be a plain https URL")
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range pushHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return nil
		}
	}
	return errors.New("endpoint isn't a known push service")
}

// pushOrigin is the endpoint's scheme://host, the VAPID audience.
func pushOrigin(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return "", errors.New("bad endpoint")
	}
	return u.Scheme + "://" + u.Host, nil
}

// deviceName is a rough label from the User-Agent, never shown to others.
func deviceName(ua string) string {
	for _, d := range []struct{ match, name string }{
		{"iPhone", "iPhone"}, {"iPad", "iPad"}, {"Android", "Android"},
		{"Macintosh", "Mac"}, {"Windows", "Windows"}, {"Linux", "Linux"},
	} {
		if strings.Contains(ua, d.match) {
			return d.name
		}
	}
	return "Browser"
}

// -- routes ---------------------------------------------------------------------------

func (h *Handler) push(ctx context.Context, req events.APIGatewayV2HTTPRequest, c *Caller, log *slog.Logger) response {
	if c.Kind != "person" {
		return errorResponse(403, "forbidden", "notifications are only in the app")
	}
	if h.Push == nil {
		return errorResponse(503, "push_off", "notifications aren't set up")
	}
	switch req.RouteKey {
	case "GET /push/key":
		key, err := h.Push.PublicKey(ctx)
		if err != nil {
			log.Error("vapid key failed", "err", err)
			return errorResponse(502, "push_error", "couldn't load the notification key; try again")
		}
		return jsonResponse(200, map[string]any{"public_key": key})
	case "POST /push/subscriptions":
		return h.subscribe(ctx, req, c, log)
	case "DELETE /push/subscriptions/{id}":
		return h.unsubscribe(ctx, req.PathParameters["id"], c, log)
	case "POST /push/test":
		return h.testPush(ctx, c, log)
	}
	return errorResponse(404, "no_route", "no such route")
}

type subscribeRequest struct {
	Endpoint       string   `json:"endpoint"`
	ExpirationTime *float64 `json:"expirationTime"` // sent by browsers; unused
	Keys           struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

func (h *Handler) subscribe(ctx context.Context, req events.APIGatewayV2HTTPRequest, c *Caller, log *slog.Logger) response {
	var body subscribeRequest
	if msg := readJSON(req, &body); msg != "" {
		return errorResponse(400, "bad_request", msg)
	}
	if err := checkPushEndpoint(body.Endpoint); err != nil {
		return errorResponse(400, "bad_request", err.Error())
	}
	s := PushSubscription{Endpoint: body.Endpoint, P256dh: body.Keys.P256dh, Auth: body.Keys.Auth}
	if _, _, err := subscriptionKeys(s); err != nil {
		return errorResponse(400, "bad_request", err.Error())
	}
	id := SubscriptionID(body.Endpoint)

	mine, err := h.Store.ListPushSubs(ctx, c.ID)
	if err != nil {
		log.Error("list push subs failed", "err", err)
		return errorResponse(502, "store_error", "couldn't save this phone; try again")
	}
	known := false
	for _, p := range mine {
		known = known || p.ID == id
	}
	if !known && len(mine) >= maxPushSubsPerPerson {
		return errorResponse(409, "too_many", "notifications are on for too many of your browsers; turn some off first")
	}
	// Saving the same phone again just refreshes it (the app re-sends its
	// subscription on every start, in case the browser rotated it).
	p := PushSub{
		Person: c.ID, ID: id, Endpoint: s.Endpoint, P256dh: s.P256dh, Auth: s.Auth,
		Device: deviceName(req.Headers["user-agent"]), SavedAt: h.now(),
	}
	if err := h.Store.PutPushSub(ctx, p); err != nil {
		log.Error("put push sub failed", "err", err)
		return errorResponse(502, "store_error", "couldn't save this phone; try again")
	}
	log.Info("push subscribed", "push_id", id, "device", p.Device, "host", hostOf(s.Endpoint), "new", !known)
	return jsonResponse(201, map[string]any{"id": id, "device": p.Device})
}

func (h *Handler) unsubscribe(ctx context.Context, id string, c *Caller, log *slog.Logger) response {
	if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		return errorResponse(404, "no_subscription", "no such subscription")
	}
	// Idempotent: removing one that's already gone is fine.
	if err := h.Store.DeletePushSub(ctx, c.ID, id); err != nil {
		log.Error("delete push sub failed", "err", err)
		return errorResponse(502, "store_error", "couldn't turn notifications off; try again")
	}
	return jsonResponse(200, map[string]any{"id": id, "status": "removed"})
}

func (h *Handler) testPush(ctx context.Context, c *Caller, log *slog.Logger) response {
	mine, err := h.Store.ListPushSubs(ctx, c.ID)
	if err != nil {
		log.Error("list push subs failed", "err", err)
		return errorResponse(502, "store_error", "couldn't find your phones; try again")
	}
	if len(mine) == 0 {
		return errorResponse(409, "not_subscribed", "notifications aren't on for any of your phones")
	}
	n := Notification{
		Title: "Notifications are on",
		Body:  "This is how the garage will tell you the door was left open.",
		Tag:   "garage-test",
		URL:   "/#/settings",
	}
	r := sendAll(ctx, h.Push, h.Store, mine, n, PushOptions{TTL: 5 * time.Minute, Urgency: "normal"}, h.now(), log)
	return jsonResponse(200, map[string]any{"sent": r.Sent, "removed": r.Removed, "failed": r.Failed})
}

// -- sending -----------------------------------------------------------------------------

// pushResult counts what happened to one notification's sends.
type pushResult struct {
	Sent, Removed, Failed int
}

// pushStore is what sendAll needs: deleting subscriptions the push service
// says are gone.
type pushStore interface {
	DeletePushSub(ctx context.Context, person, id string) error
}

// freshSub is how long a just-saved subscription is never taken for gone.
// FCM has been seen answering 410 for a subscription made under a second
// before, which would otherwise delete a phone that just turned alerts on.
const freshSub = time.Minute

// sendAll pushes n to every subscription in parallel and deletes the ones
// the push service has dropped (404/410). One try each: the caller decides
// whether anything is worth sending again later.
func sendAll(ctx context.Context, p Pusher, store pushStore, subs []PushSub, n Notification, o PushOptions, now time.Time, log *slog.Logger) pushResult {
	payload, _ := json.Marshal(n)
	var mu sync.Mutex
	var r pushResult
	var wg sync.WaitGroup
	for _, s := range subs {
		wg.Go(func() {
			err := p.Send(ctx, s.subscription(), payload, o)
			attrs := []any{"push_id", s.ID, "person", s.Person, "host", hostOf(s.Endpoint)}
			var pe *PushError
			switch {
			case err == nil:
				mu.Lock()
				r.Sent++
				mu.Unlock()
				return
			case errors.As(err, &pe) && pe.Gone() && now.Sub(s.SavedAt) < freshSub:
				log.Warn("push sub just saved but answered gone; kept", append(attrs, "status", pe.Status)...)
				mu.Lock()
				r.Failed++
				mu.Unlock()
			case errors.As(err, &pe) && pe.Gone():
				if derr := store.DeletePushSub(ctx, s.Person, s.ID); derr != nil {
					log.Error("delete gone push sub failed", append(attrs, "err", derr)...)
				}
				log.Info("push sub gone; deleted", append(attrs, "status", pe.Status)...)
				mu.Lock()
				r.Removed++
				mu.Unlock()
			default:
				log.Warn("push failed", append(attrs, "err", err)...)
				mu.Lock()
				r.Failed++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return r
}

// hostOf is an endpoint's host, for logs: the full URL identifies the phone,
// so it's never logged.
func hostOf(endpoint string) string {
	if u, err := url.Parse(endpoint); err == nil {
		return u.Hostname()
	}
	return ""
}
