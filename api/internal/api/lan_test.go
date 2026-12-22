package api

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// -- fake store: LAN keys and the probe -------------------------------------------

func (f *fakeStore) AddLanKey(_ context.Context, sub string, k LanKey, max int) error {
	p := f.people[sub]
	if p == nil || p.Status == StatusRemoved {
		return ErrNotFound
	}
	for i, old := range p.LanKeys {
		if old.ID == k.ID {
			p.LanKeys[i] = k
			return nil
		}
	}
	if len(p.LanKeys) >= max {
		return ErrTooMany
	}
	p.LanKeys = append(p.LanKeys, k)
	return nil
}

func (f *fakeStore) RemoveLanKey(_ context.Context, sub, id string) error {
	p := f.people[sub]
	if p == nil {
		return ErrNotFound
	}
	for i, k := range p.LanKeys {
		if k.ID == id {
			p.LanKeys = append(p.LanKeys[:i], p.LanKeys[i+1:]...)
			return nil
		}
	}
	return ErrNotFound
}

func (f *fakeStore) PutLanProbe(_ context.Context, _ string, p LanProbe) error {
	f.lanProbe = &p
	return nil
}

func (f *fakeStore) GetLanProbe(context.Context, string) (*LanProbe, error) { return f.lanProbe, nil }

// -- helpers ------------------------------------------------------------------------

const lanRP = "d2kcrt1ymeqae1.cloudfront.net"

func lanHandler() (*Handler, *fakeStore, *fakeDoor) {
	h, store, door, _ := peopleHandler()
	h.LanRPID = lanRP
	return h, store, door
}

func ecSPKI(t *testing.T, curve elliptic.Curve) string {
	k, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	return b64u(der)
}

func addKey(t *testing.T, h *Handler, token, id, spki, label string) (int, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"id": id, "spki": spki, "label": label})
	status, resp, _ := call(t, h, request("POST", "/me/lan-keys", token, string(body)))
	return status, resp
}

// lastACL is the last allow-list published, retained, on the config topic.
func lastACL(t *testing.T, door *fakeDoor) ACLDoc {
	t.Helper()
	if len(door.retained) == 0 {
		t.Fatal("no allow-list published")
	}
	last := door.retained[len(door.retained)-1]
	if last.topic != "garage/door-1/config" {
		t.Fatalf("published to %s", last.topic)
	}
	var doc ACLDoc
	if err := json.Unmarshal(last.payload, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

var momKeyID = b64u([]byte("mom's iphone credential id"))

// -- tests --------------------------------------------------------------------------

func TestEnrolPublishesTheAllowList(t *testing.T) {
	h, store, door := lanHandler()
	pusher := newFakePusher()
	h.Push = pusher
	store.p().subs = map[string]PushSub{"sub-me/p-admin": {ID: "p-admin", Person: "sub-me", Endpoint: "https://web.push.apple.com/x"}}
	spki := ecSPKI(t, elliptic.P256())
	status, resp := addKey(t, h, "jwt:sub-mom", momKeyID, spki, "  iPhone ")
	if status != 201 || resp["label"] != "iPhone" || resp["published"] != true {
		t.Fatalf("got %d %v", status, resp)
	}
	doc := lastACL(t, door)
	if doc.V != 1 || doc.RPID != lanRP || doc.Origin != "https://"+lanRP || len(doc.People) != 1 {
		t.Fatalf("list %+v", doc)
	}
	if p := doc.People[0]; p.Name != "Mom" || p.Status != StatusActive || len(p.Keys) != 1 || p.Keys[0].SPKI != spki {
		t.Fatalf("person %+v", p)
	}
	if n := len(store.adminLog); n == 0 || store.adminLog[n-1].Action != "lan_key.add" {
		t.Fatalf("not audited: %+v", store.adminLog)
	}
	if got := pusher.sent["https://web.push.apple.com/x"]; !strings.Contains(got.Body, "Mom turned on home access (iPhone)") {
		t.Fatalf("admins not told: %+v", pusher.sent)
	}
	// The app sees it in GET /me.
	_, me, _ := call(t, h, request("GET", "/me", "jwt:sub-mom", ""))
	if keys, _ := me["lan_keys"].([]any); len(keys) != 1 || me["home_access"] != true {
		t.Fatalf("me %v", me)
	}
}

func TestEnrolRefusals(t *testing.T) {
	rsa1024, _ := rsa.GenerateKey(rand.Reader, 1024)
	weak, _ := x509.MarshalPKIXPublicKey(&rsa1024.PublicKey)
	good := ecSPKI(t, elliptic.P256())
	cases := map[string]struct {
		token, id, spki, label string
		want                   int
	}{
		"voice key":        {goodToken, momKeyID, good, "x", 403},
		"bad id":           {"jwt:sub-mom", "!!!", good, "x", 400},
		"short id":         {"jwt:sub-mom", b64u([]byte("short")), good, "x", 400},
		"not a key":        {"jwt:sub-mom", momKeyID, b64u([]byte("not a key")), "x", 400},
		"P-384":            {"jwt:sub-mom", momKeyID, ecSPKI(t, elliptic.P384()), "x", 400},
		"RSA 1024":         {"jwt:sub-mom", momKeyID, b64u(weak), "x", 400},
		"long label":       {"jwt:sub-mom", momKeyID, good, strings.Repeat("a", 41), 400},
		"control in label": {"jwt:sub-mom", momKeyID, good, "a\x07b", 400},
		"not set up":       {"jwt:sub-stranger", momKeyID, good, "x", 403},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h, _, door := lanHandler()
			if status, resp := addKey(t, h, tc.token, tc.id, tc.spki, tc.label); status != tc.want {
				t.Fatalf("got %d %v, want %d", status, resp, tc.want)
			}
			if len(door.retained) != 0 {
				t.Fatal("published after a refusal")
			}
		})
	}
}

func TestEnrolCapAndOff(t *testing.T) {
	h, _, door := lanHandler()
	for i := range MaxLanKeys {
		id := b64u([]byte("credential-id-number-" + string(rune('a'+i))))
		if status, resp := addKey(t, h, "jwt:sub-mom", id, ecSPKI(t, elliptic.P256()), "phone"); status != 201 {
			t.Fatalf("key %d: %d %v", i, status, resp)
		}
	}
	if status, _ := addKey(t, h, "jwt:sub-mom", momKeyID, ecSPKI(t, elliptic.P256()), "one too many"); status != 409 {
		t.Fatalf("sixth key: %d", status)
	}
	// Home access off: the route says so and nothing is published.
	h.LanRPID = ""
	door.retained = nil
	if status, _ := addKey(t, h, "jwt:sub-mom", momKeyID, ecSPKI(t, elliptic.P256()), "x"); status != 404 {
		t.Fatalf("off: %d", status)
	}
}

func TestRemoveKeys(t *testing.T) {
	h, store, door := lanHandler()
	addKey(t, h, "jwt:sub-mom", momKeyID, ecSPKI(t, elliptic.P256()), "iPhone")

	del := request("DELETE", "/me/lan-keys/{id}", "jwt:sub-mom", "")
	del.PathParameters["id"] = "nope"
	if status, _, _ := call(t, h, del); status != 404 {
		t.Fatalf("missing key: %d", status)
	}
	// Family can't use the admin route.
	adm := request("DELETE", "/admin/people/{id}/lan-keys/{key}", "jwt:sub-mom", "")
	adm.PathParameters["id"], adm.PathParameters["key"] = "sub-mom", momKeyID
	if status, _, _ := call(t, h, adm); status != 403 {
		t.Fatalf("family on the admin route: %d", status)
	}
	adm.Headers["authorization"] = "Bearer jwt-admin:sub-me"
	if status, resp, _ := call(t, h, adm); status != 200 || resp["published"] != true {
		t.Fatalf("admin remove: %d %v", status, resp)
	}
	if len(store.people["sub-mom"].LanKeys) != 0 || len(lastACL(t, door).People) != 0 {
		t.Fatal("key still there")
	}
}

func TestRestrictAndRemoveRepublish(t *testing.T) {
	h, _, door := lanHandler()
	addKey(t, h, "jwt:sub-mom", momKeyID, ecSPKI(t, elliptic.P256()), "iPhone")
	act := func(action string) {
		req := request("POST", "/admin/people/{id}/{action}", "jwt-admin:sub-me", "")
		req.PathParameters["id"], req.PathParameters["action"] = "sub-mom", action
		if status, resp, _ := call(t, h, req); status != 200 || resp["published"] != true {
			t.Fatalf("%s: %d %v", action, status, resp)
		}
	}
	act("restrict")
	if p := lastACL(t, door).People; len(p) != 1 || p[0].Status != StatusRestricted {
		t.Fatalf("after restrict: %+v", p)
	}
	act("allow")
	if p := lastACL(t, door).People; p[0].Status != StatusActive {
		t.Fatalf("after allow: %+v", p)
	}
	act("remove")
	if p := lastACL(t, door).People; len(p) != 0 {
		t.Fatalf("removed people are off the list: %+v", p)
	}
}

func TestStatusCarriesWhereThePiIs(t *testing.T) {
	h, store, door := lanHandler()
	reported := map[string]any{
		"state": "CLOSED", "state_since": 1, "source": "local", "reason": "boot", "reported_at": unixSeconds(t0) - 30,
		"lan": map[string]any{"ip": "192.168.12.21", "port": 4443, "fingerprint": "AB:CD", "host": "garage.local",
			"acl": map[string]any{"fresh": true}, "queued": 2},
	}
	door.shadow, _ = json.Marshal(map[string]any{"state": map[string]any{"reported": reported}})

	_, fam, _ := call(t, h, request("GET", "/doors/{door}/status", "jwt:sub-mom", ""))
	lan, _ := fam["lan"].(map[string]any)
	if lan["ip"] != "192.168.12.21" || lan["fingerprint"] != "AB:CD" || lan["acl"] != nil || fam["online"] != true {
		t.Fatalf("family status %v", fam)
	}
	_, adm, _ := call(t, h, request("GET", "/doors/{door}/status", "jwt-admin:sub-me", ""))
	if lan, _ := adm["lan"].(map[string]any); lan["queued"] == nil {
		t.Fatalf("admin status %v", adm)
	}
	_, key, _ := call(t, h, request("GET", "/doors/{door}/status", goodToken, ""))
	if key["lan"] != nil {
		t.Fatal("voice keys don't get the Pi's address")
	}

	// IoT Core says the Pi dropped after its last report: offline at once.
	store.p().presence = Presence{Event: "disconnected", AtMS: t0.Add(-10 * time.Second).UnixMilli()}
	_, off, _ := call(t, h, request("GET", "/doors/{door}/status", "jwt:sub-mom", ""))
	if off["online"] != false || off["link"] != "disconnected" {
		t.Fatalf("after a disconnect: %v", off)
	}
	// An older disconnect (before the last report) doesn't count.
	store.p().presence = Presence{Event: "disconnected", AtMS: t0.Add(-time.Hour).UnixMilli()}
	if _, on, _ := call(t, h, request("GET", "/doors/{door}/status", "jwt:sub-mom", "")); on["online"] != true {
		t.Fatalf("old disconnect: %v", on)
	}
}

func TestProbeIsRecorded(t *testing.T) {
	h, store, door := lanHandler()
	door.shadow, _ = json.Marshal(map[string]any{"state": map[string]any{"reported": map[string]any{
		"state": "CLOSED", "state_since": 1, "reported_at": unixSeconds(t0),
	}}})
	var metrics []map[string]float64
	h.Metrics = func(_ time.Time, m map[string]float64) { metrics = append(metrics, m) }

	req := request("GET", "/doors/{door}/status", "jwt:sub-mom", "")
	req.Headers["x-lan-probe"] = "ok=1;ms=142.5"
	call(t, h, req)
	if p := store.lanProbe; p == nil || !p.OK || p.MS != 142.5 || p.By != "Mom" {
		t.Fatalf("probe %+v", p)
	}
	if len(metrics) != 1 || metrics[0]["LanProbeOk"] != 1 || metrics[0]["LanProbeMs"] != 142.5 {
		t.Fatalf("metrics %v", metrics)
	}
	// Admins see it in Settings; family don't.
	_, adm, _ := call(t, h, request("GET", "/doors/{door}/settings", "jwt-admin:sub-me", ""))
	if adm["lan_probe"] == nil {
		t.Fatalf("admin settings %v", adm)
	}
	_, fam, _ := call(t, h, request("GET", "/doors/{door}/settings", "jwt:sub-mom", ""))
	if fam["lan_probe"] != nil {
		t.Fatal("family see the probe")
	}
	// Junk and voice keys are ignored.
	store.lanProbe = nil
	for _, junk := range []string{"ok=1", "ms=5", "ok=1;ms=-1", "ok=1;ms=NaN", "ok=1;ms=9e9"} {
		req.Headers["x-lan-probe"] = junk
		call(t, h, req)
	}
	key := request("GET", "/doors/{door}/status", goodToken, "")
	key.Headers["x-lan-probe"] = "ok=1;ms=5"
	call(t, h, key)
	if store.lanProbe != nil {
		t.Fatalf("recorded %+v", store.lanProbe)
	}
}

func TestBuildACL(t *testing.T) {
	k := func(id, at string) LanKey { return LanKey{ID: id, SPKI: "c3BraQ", Label: id, AddedAt: at} }
	doc := BuildACL([]Person{
		{Sub: "z", Name: "Zed", Role: RoleFamily, Status: StatusActive, LanKeys: []LanKey{k("b", "2"), k("a", "1")}},
		{Sub: "a", Name: "Ann", Role: RoleAdmin, Status: StatusRestricted, LanKeys: []LanKey{k("c", "1")}},
		{Sub: "r", Name: "Gone", Status: StatusRemoved, LanKeys: []LanKey{k("d", "1")}},
		{Sub: "n", Name: "NoKeys", Status: StatusActive},
	}, "1", lanRP, t0)
	if len(doc.People) != 2 || doc.People[0].Name != "Ann" || doc.People[1].Keys[0].ID != "a" {
		t.Fatalf("%+v", doc)
	}
}

func TestDailyRefresh(t *testing.T) {
	_, store, door := lanHandler()
	store.people["sub-mom"].LanKeys = []LanKey{{ID: momKeyID, SPKI: "c3BraQ", Label: "iPhone"}}
	a := &Alerter{Door: "1", Store: store, DoorLink: door, LanRPID: lanRP, TopicPrefix: "garage/door-1"}
	for _, tc := range []struct {
		at   time.Time
		want bool
	}{
		{time.Date(2026, 12, 22, 9, 0, 30, 0, time.UTC), true},
		{time.Date(2026, 12, 22, 9, 4, 59, 0, time.UTC), true},
		{time.Date(2026, 12, 22, 9, 5, 0, 0, time.UTC), false},
		{time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC), false},
	} {
		a.Now = func() time.Time { return tc.at }
		did, err := a.RefreshACL(context.Background())
		if err != nil || did != tc.want {
			t.Fatalf("%v: %v %v", tc.at, did, err)
		}
	}
	if len(lastACL(t, door).People) != 1 {
		t.Fatal("daily list wrong")
	}
	a.LanRPID = ""
	a.Now = func() time.Time { return time.Date(2026, 12, 22, 9, 1, 0, 0, time.UTC) }
	if did, _ := a.RefreshACL(context.Background()); did {
		t.Fatal("published with home access off")
	}
}
