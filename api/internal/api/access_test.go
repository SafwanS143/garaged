package api

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

// Who may use each route. A new route fails TestWhoMayDoWhat until it's here,
// so opening one to voice keys, say, is always a decision and never an accident.
const (
	anyone     = "voice keys and people"
	peopleOnly = "people"
	adminsOnly = "admins"
	googleOnly = "google"
)

var access = map[string]string{
	"GET /doors/{door}/status":         anyone,
	"POST /doors/{door}/commands":      anyone, // which intents: TestCloseOnlyTokenCantOpen
	"GET /doors/{door}/commands/{id}":  anyone,
	"POST /doors/{door}/snapshots":     anyone,
	"GET /doors/{door}/snapshots/{id}": anyone,
	"GET /me":                          anyone,

	"GET /doors/{door}/events":                peopleOnly,
	"POST /doors/{door}/live":                 peopleOnly,
	"GET /doors/{door}/detections/{id}/photo": peopleOnly,
	"GET /doors/{door}/settings":              peopleOnly,
	"GET /push/key":                           peopleOnly,
	"POST /push/subscriptions":                peopleOnly,
	"DELETE /push/subscriptions/{id}":         peopleOnly,
	"POST /push/test":                         peopleOnly,
	"PUT /me/cat-alerts":                      peopleOnly,
	"PUT /me/google-pin":                      peopleOnly,
	"DELETE /me/google-pin":                   peopleOnly,
	"POST /me/lan-keys":                       peopleOnly,
	"DELETE /me/lan-keys/{id}":                peopleOnly,

	"PUT /doors/{door}/settings":                adminsOnly,
	"GET /doors/{door}/health/travel":           adminsOnly,
	"POST /doors/{door}/health/travel/baseline": adminsOnly,
	"GET /admin/keys":                           adminsOnly,
	"POST /admin/keys":                          adminsOnly,
	"POST /admin/keys/{id}/{action}":            adminsOnly,
	"GET /admin/people":                         adminsOnly,
	"POST /admin/people":                        adminsOnly,
	"POST /admin/people/{id}/{action}":          adminsOnly,
	"DELETE /admin/people/{id}/lan-keys/{key}":  adminsOnly,

	"POST /google/fulfillment": googleOnly,
}

const (
	closeOnlyToken  = "gdt_CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC"
	restrictedToken = "gdt_DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD"
	revokedToken    = "gdt_EEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEE"
)

// everythingOn is a handler with every optional part set up, so no route is
// refused only because its feature is off.
func everythingOn(t testing.TB) (*Handler, *fakeStore, *fakeDoor) {
	t.Helper()
	h, store, door, _ := peopleHandler()
	h.Google, h.Live, h.Push, h.LanRPID = googleVerifier{}, &fakeLive{}, newFakePusher(), lanRP
	door.shadow = doorShadow("CLOSED", t0)
	for _, p := range store.people {
		p.Cats = DefaultCatAlerts
	}
	store.people["sub-paused"] = &Person{Sub: "sub-paused", Name: "Paused", Role: RoleAdmin, Status: StatusRestricted}
	store.people["sub-gone"] = &Person{Sub: "sub-gone", Name: "Gone", Role: RoleAdmin, Status: StatusRemoved}
	store.tokens[HashToken(closeOnlyToken)] = &Token{ID: "t-2", Name: "Close", Scope: "close-only"}
	store.tokens[HashToken(restrictedToken)] = &Token{ID: "t-3", Name: "Paused", Scope: "operate", Restricted: true}
	store.tokens[HashToken(revokedToken)] = &Token{ID: "t-4", Name: "Gone", Scope: "operate", Revoked: true}
	return h, store, door
}

func TestWhoMayDoWhat(t *testing.T) {
	callers := []struct {
		name, token string
		may         []string // the kinds of route it may use
	}{
		{"voice key", goodToken, []string{anyone}},
		{"close-only voice key", closeOnlyToken, []string{anyone}},
		{"family", "jwt:sub-mom", []string{anyone, peopleOnly}},
		{"admin", "jwt-admin:sub-me", []string{anyone, peopleOnly, adminsOnly}},
		{"google", "goog:sub-mom", []string{googleOnly}},
		{"nobody", "", nil},
		{"revoked voice key", revokedToken, nil},
		{"restricted voice key", restrictedToken, nil},
		// An admin's token stays good for up to an hour after they're cut off.
		{"restricted admin", "jwt-admin:sub-paused", nil},
		{"removed admin", "jwt-admin:sub-gone", nil},
		{"signed in but never added", "jwt-admin:sub-stranger", nil},
	}
	// The stranger and fuzz tests go by allRoutes: it must have them all too.
	same(t, "allRoutes and the routes in infra/main", slices.Sorted(slices.Values(allRoutes)), gatewayRoutes(t))
	for _, route := range gatewayRoutes(t) {
		kind := access[route]
		if kind == "" {
			t.Errorf("%s: say who may use it in the access table", route)
			continue
		}
		method, path, _ := strings.Cut(route, " ")
		for _, c := range callers {
			h, store, door := everythingOn(t)
			before := mustJSON([]any{store.people, store.tokens})
			req := request(method, path, c.token, `{"intent":"close","name":"New","email":"new@example.com","admin":true,`+
				`"open_alert_min":15,"pin":"4826","mode":"all"}`)
			req.PathParameters = map[string]string{"door": "1", "id": "t-1", "key": "k", "action": "revoke"}
			status, body, _ := call(t, h, req)
			refused := status == http.StatusUnauthorized || status == http.StatusForbidden
			if allowed := slices.Contains(c.may, kind); allowed == refused {
				t.Errorf("%s as %s: got %d %v; the route is for %s", route, c.name, status, body["error"], kind)
			}
			if refused && (len(door.sent)+len(door.retained)+len(store.adminLog)+len(store.limits) != 0 ||
				mustJSON([]any{store.people, store.tokens}) != before) {
				t.Errorf("%s as %s: refused, but something changed", route, c.name)
			}
		}
	}
}
