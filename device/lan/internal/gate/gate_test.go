package gate

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SafwanS143/garaged/device/lan/internal/acl"
	"github.com/SafwanS143/garaged/device/lan/internal/garaged"
	"github.com/SafwanS143/garaged/device/lan/internal/passkey"
)

const (
	rpID    = "d2kcrt1ymeqae1.cloudfront.net"
	piFP    = "AA:BB:CC"
	phoneFP = "11:22:33"
)

// -- fakes ------------------------------------------------------------------------

type fakeConn struct {
	in     chan []byte
	mu     sync.Mutex
	out    []map[string]any
	closed bool
	authed bool
	fp     string
	sent   chan map[string]any
}

func newConn() *fakeConn {
	return &fakeConn{in: make(chan []byte, 16), fp: phoneFP, sent: make(chan map[string]any, 64)}
}

func (c *fakeConn) Messages() <-chan []byte { return c.in }
func (c *fakeConn) Send(b []byte) error {
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	c.mu.Lock()
	c.out = append(c.out, m)
	c.mu.Unlock()
	c.sent <- m
	return nil
}
func (c *fakeConn) Close()                  { c.mu.Lock(); c.closed = true; c.mu.Unlock() }
func (c *fakeConn) MarkAuthenticated()      { c.mu.Lock(); c.authed = true; c.mu.Unlock() }
func (c *fakeConn) PeerFingerprint() string { return c.fp }
func (c *fakeConn) Label() string           { return "test" }

func (c *fakeConn) send(t *testing.T, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	c.in <- b
}

// next waits for the Pi's next message.
func (c *fakeConn) next(t *testing.T) map[string]any {
	t.Helper()
	select {
	case m := <-c.sent:
		return m
	case <-time.After(3 * time.Second):
		t.Fatal("no message from the Pi")
		return nil
	}
}

type fakeDoor struct {
	mu       sync.Mutex
	commands []garaged.Command
	status   garaged.Status
	err      error
	refuse   *garaged.ErrRefused
}

func (d *fakeDoor) Status(context.Context) (garaged.Status, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.status, d.err
}

func (d *fakeDoor) Command(_ context.Context, c garaged.Command) (garaged.Result, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.commands = append(d.commands, c)
	if d.refuse != nil {
		return garaged.Result{}, d.refuse
	}
	return garaged.Result{OK: true, Code: "pressed", Message: "opening", State: "OPENING", RelayMS: 2}, nil
}

func (d *fakeDoor) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.commands)
}

type fakeACL struct {
	list *acl.List
	err  error
}

func (a *fakeACL) Get() (*acl.List, error) { return a.list, a.err }

type phone struct {
	key *ecdsa.PrivateKey
	id  string
}

func newPhone(t *testing.T, id string) *phone {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &phone{k, id}
}

func (p *phone) aclKey(t *testing.T) acl.Key {
	der, err := x509.MarshalPKIXPublicKey(&p.key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return acl.Key{ID: p.id, SPKI: b64.EncodeToString(der), Label: "iPhone"}
}

// auth is the message a real phone sends: an assertion over
// BindChallenge(nonce, Pi, phone). spoil lets a test break one part.
func (p *phone) auth(t *testing.T, nonce []byte, pn bool, spoil func(cd map[string]any, ad []byte) []byte) map[string]any {
	cd := map[string]any{
		"type":      "webauthn.get",
		"challenge": b64.EncodeToString(passkey.BindChallenge(nonce, piFP, phoneFP)),
		"origin":    "https://" + rpID,
	}
	rp := sha256.Sum256([]byte(rpID))
	ad := append(rp[:], 0x05, 0, 0, 0, 1) // user present + verified
	if spoil != nil {
		ad = spoil(cd, ad)
	}
	cdJSON, _ := json.Marshal(cd)
	h := sha256.Sum256(cdJSON)
	digest := sha256.Sum256(append(append([]byte{}, ad...), h[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, p.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]any{
		"t": "auth", "id": p.id, "ad": b64.EncodeToString(ad), "cd": b64.EncodeToString(cdJSON), "sig": b64.EncodeToString(sig),
	}
	if pn {
		m["pn"] = b64.EncodeToString(nonce)
	}
	return m
}

type rig struct {
	g     *Gate
	door  *fakeDoor
	acl   *fakeACL
	mom   *phone
	dad   *phone
	clock *time.Time
}

func newRig(t *testing.T) *rig {
	mom, dad := newPhone(t, "bW9tLWtleQ"), newPhone(t, "ZGFkLWtleQ")
	list := &acl.List{V: 1, Door: "1", RPID: rpID, Origin: "https://" + rpID, People: []acl.Person{
		{Sub: "sub-mom", Name: "Mom", Role: "family", Status: "active", Keys: []acl.Key{mom.aclKey(t)}},
		{Sub: "sub-dad", Name: "Dad", Role: "family", Status: "restricted", Keys: []acl.Key{dad.aclKey(t)}},
	}}
	door := &fakeDoor{}
	door.status.State = "CLOSED"
	door.status.ACL.Fresh, door.status.ACL.Present = true, true
	now := time.Unix(1_800_000_000, 0)
	r := &rig{door: door, acl: &fakeACL{list: list}, mom: mom, dad: dad, clock: &now}
	r.g = &Gate{
		PiFingerprint: piFP, ACL: r.acl, Door: door, Limits: &Limiter{},
		AuthTimeout: 300 * time.Millisecond, SessionMax: time.Minute, Linger: 20 * time.Millisecond,
		Now:  func() time.Time { return *r.clock },
		Logf: t.Logf,
	}
	return r
}

// open starts a session and returns its connection and the hello nonce.
func (r *rig) open(t *testing.T) (*fakeConn, []byte, chan struct{}) {
	c := newConn()
	done := make(chan struct{})
	go func() { r.g.Serve(c); close(done) }()
	hello := c.next(t)
	if hello["t"] != "hello" {
		t.Fatalf("first message %v, want hello", hello)
	}
	nonce, err := b64.DecodeString(hello["nonce"].(string))
	if err != nil || len(nonce) != 32 {
		t.Fatalf("hello nonce %v", hello["nonce"])
	}
	return c, nonce, done
}

func waitDone(t *testing.T, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("session didn't end")
	}
}

func randomNonce() []byte {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return b
}

// -- tests ------------------------------------------------------------------------

func TestOpenAfterPasskey(t *testing.T) {
	r := newRig(t)
	c, nonce, done := r.open(t)
	c.send(t, r.mom.auth(t, nonce, false, nil))
	a := c.next(t)
	if a["ok"] != true || a["name"] != "Mom" {
		t.Fatalf("auth %v", a)
	}
	if st, _ := a["status"].(map[string]any); st["state"] != "CLOSED" {
		t.Fatalf("auth carries the door: %v", a)
	}
	c.send(t, map[string]any{"t": "cmd", "id": "h-0123456789", "intent": "open"})
	ack := c.next(t)
	if ack["t"] != "ack" || ack["ok"] != true || ack["code"] != "pressed" || ack["id"] != "h-0123456789" {
		t.Fatalf("ack %v", ack)
	}
	if got := r.door.commands; len(got) != 1 || got[0].Person != "sub-mom" || got[0].Key != r.mom.id || got[0].Intent != "open" {
		t.Fatalf("garaged got %+v", got)
	}
	c.send(t, map[string]any{"t": "status"})
	if st := c.next(t); st["t"] != "status" || st["state"] != "CLOSED" {
		t.Fatalf("status %v", st)
	}
	close(c.in)
	waitDone(t, done)
	if !c.authed {
		t.Fatal("session never marked authenticated")
	}
}

func TestOneTapWithPhoneNonce(t *testing.T) {
	r := newRig(t)
	pn := randomNonce()
	c, _, done := r.open(t)
	c.send(t, r.mom.auth(t, pn, true, nil))
	if a := c.next(t); a["ok"] != true {
		t.Fatalf("one-tap auth %v", a)
	}
	close(c.in)
	waitDone(t, done)

	// The same phone nonce again, even from the same phone, is refused.
	c2, _, done2 := r.open(t)
	c2.send(t, r.mom.auth(t, pn, true, nil))
	if a := c2.next(t); a["ok"] != false || a["code"] != CodeBadPasskey {
		t.Fatalf("reused pn %v", a)
	}
	waitDone(t, done2)
}

// The LAN stranger test: everything a stranger on the Wi-Fi can try is
// refused, and nothing reaches garaged.
func TestStrangers(t *testing.T) {
	stranger := newPhone(t, "c3RyYW5nZXI")
	cases := []struct {
		name string
		msg  func(r *rig, nonce []byte) any
		code string // "" = closed without a reason
	}{
		{"command before auth", func(r *rig, n []byte) any {
			return map[string]any{"t": "cmd", "id": "h-0123456789", "intent": "open"}
		}, CodeBadMessage},
		{"status before auth", func(r *rig, n []byte) any { return map[string]any{"t": "status"} }, CodeBadMessage},
		{"not JSON", func(r *rig, n []byte) any { return "garbage{" }, ""},
		{"huge message", func(r *rig, n []byte) any { return map[string]any{"t": "auth", "id": strings.Repeat("A", 5000)} }, ""},
		{"unknown key", func(r *rig, n []byte) any { return stranger.auth(t, n, false, nil) }, CodeUnknownKey},
		{"key id of Mom, signed by a stranger", func(r *rig, n []byte) any {
			m := stranger.auth(t, n, false, nil)
			m["id"] = r.mom.id
			return m
		}, CodeBadPasskey},
		{"wrong nonce", func(r *rig, n []byte) any { return r.mom.auth(t, randomNonce(), false, nil) }, CodeBadPasskey},
		{"short phone nonce", func(r *rig, n []byte) any {
			m := r.mom.auth(t, n, false, nil)
			m["pn"] = b64.EncodeToString([]byte("short"))
			return m
		}, CodeBadPasskey},
		{"signed for another session (other phone fingerprint)", func(r *rig, n []byte) any {
			return r.mom.auth(t, n, false, func(cd map[string]any, ad []byte) []byte {
				cd["challenge"] = b64.EncodeToString(passkey.BindChallenge(n, piFP, "99:99:99"))
				return ad
			})
		}, CodeBadPasskey},
		{"signed for another Pi", func(r *rig, n []byte) any {
			return r.mom.auth(t, n, false, func(cd map[string]any, ad []byte) []byte {
				cd["challenge"] = b64.EncodeToString(passkey.BindChallenge(n, "EE:EE", phoneFP))
				return ad
			})
		}, CodeBadPasskey},
		{"other origin", func(r *rig, n []byte) any {
			return r.mom.auth(t, n, false, func(cd map[string]any, ad []byte) []byte {
				cd["origin"] = "https://evil.example"
				return ad
			})
		}, CodeBadPasskey},
		{"registration, not sign-in", func(r *rig, n []byte) any {
			return r.mom.auth(t, n, false, func(cd map[string]any, ad []byte) []byte {
				cd["type"] = "webauthn.create"
				return ad
			})
		}, CodeBadPasskey},
		{"no Face ID (user not verified)", func(r *rig, n []byte) any {
			return r.mom.auth(t, n, false, func(cd map[string]any, ad []byte) []byte {
				ad[32] = 0x01
				return ad
			})
		}, CodeBadPasskey},
		{"other relying party", func(r *rig, n []byte) any {
			return r.mom.auth(t, n, false, func(cd map[string]any, ad []byte) []byte {
				rp := sha256.Sum256([]byte("evil.example"))
				copy(ad, rp[:])
				return ad
			})
		}, CodeBadPasskey},
		{"tampered signature", func(r *rig, n []byte) any {
			m := r.mom.auth(t, n, false, nil)
			sig, _ := b64.DecodeString(m["sig"].(string))
			sig[len(sig)-1] ^= 1
			m["sig"] = b64.EncodeToString(sig)
			return m
		}, CodeBadPasskey},
		{"bad base64", func(r *rig, n []byte) any {
			m := r.mom.auth(t, n, false, nil)
			m["ad"] = "!!!"
			return m
		}, CodeBadPasskey},
		{"restricted person, good passkey", func(r *rig, n []byte) any { return r.dad.auth(t, n, false, nil) }, CodeRestricted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			c, nonce, done := r.open(t)
			msg := tc.msg(r, nonce)
			if s, ok := msg.(string); ok {
				c.in <- []byte(s)
			} else {
				c.send(t, msg)
			}
			waitDone(t, done)
			// Then anything else it sends goes nowhere.
			if r.door.count() != 0 {
				t.Fatalf("garaged got %d commands", r.door.count())
			}
			if c.authed {
				t.Fatal("marked authenticated")
			}
			c.mu.Lock()
			last := c.out[len(c.out)-1]
			c.mu.Unlock()
			if tc.code == "" {
				if last["t"] != "hello" {
					t.Fatalf("expected a silent close, got %v", last)
				}
				return
			}
			if last["t"] != "auth" || last["ok"] != false || last["code"] != tc.code {
				t.Fatalf("got %v, want auth refused with %s", last, tc.code)
			}
		})
	}
}

func TestSilentPhoneIsDropped(t *testing.T) {
	r := newRig(t)
	c, _, done := r.open(t)
	waitDone(t, done) // AuthTimeout 300 ms
	if a := c.next(t); a["code"] != CodeTimeout {
		t.Fatalf("got %v", a)
	}
}

func TestStaleOrMissingList(t *testing.T) {
	t.Run("stale", func(t *testing.T) {
		r := newRig(t)
		r.door.status.ACL.Fresh = false
		r.door.status.ACL.AgeS = 8 * 86400
		c, nonce, done := r.open(t)
		c.send(t, r.mom.auth(t, nonce, false, nil))
		if a := c.next(t); a["code"] != CodeStale {
			t.Fatalf("got %v", a)
		}
		waitDone(t, done)
	})
	t.Run("no list", func(t *testing.T) {
		r := newRig(t)
		r.acl.list, r.acl.err = nil, acl.ErrNoList
		c, nonce, done := r.open(t)
		c.send(t, r.mom.auth(t, nonce, false, nil))
		if a := c.next(t); a["code"] != CodeNoList {
			t.Fatalf("got %v", a)
		}
		waitDone(t, done)
	})
	t.Run("garaged down", func(t *testing.T) {
		r := newRig(t)
		r.door.err = errors.New("no socket")
		c, nonce, done := r.open(t)
		c.send(t, r.mom.auth(t, nonce, false, nil))
		if a := c.next(t); a["code"] != CodeGarage {
			t.Fatalf("got %v", a)
		}
		waitDone(t, done)
	})
}

func TestRateLimitPerPerson(t *testing.T) {
	r := newRig(t)
	c, nonce, done := r.open(t)
	c.send(t, r.mom.auth(t, nonce, false, nil))
	c.next(t)
	cmd := func(id, intent string) map[string]any {
		c.send(t, map[string]any{"t": "cmd", "id": id, "intent": intent})
		return c.next(t)
	}
	if a := cmd("h-aaaaaaaaaa", "open"); a["ok"] != true {
		t.Fatalf("first %v", a)
	}
	if a := cmd("h-bbbbbbbbbb", "close"); a["code"] != CodeLimit {
		t.Fatalf("second within 3 s: %v", a)
	}
	if a := cmd("h-cccccccccc", "stop"); a["ok"] != true {
		t.Fatalf("stop is exempt: %v", a)
	}
	*r.clock = r.clock.Add(3 * time.Second)
	if a := cmd("h-dddddddddd", "close"); a["ok"] != true {
		t.Fatalf("after 3 s: %v", a)
	}
	if a := cmd("bad id", "open"); a["code"] != "invalid" {
		t.Fatalf("bad id %v", a)
	}
	if a := cmd("h-eeeeeeeeee", "dance"); a["code"] != "invalid" {
		t.Fatalf("bad intent %v", a)
	}
	close(c.in)
	waitDone(t, done)
	if r.door.count() != 3 {
		t.Fatalf("garaged got %d commands, want 3", r.door.count())
	}
}

func TestHourlyLimit(t *testing.T) {
	l := &Limiter{}
	now := time.Unix(1_800_000_000, 0)
	for i := range 20 {
		if _, rule := l.Take("p", now.Add(time.Duration(i)*4*time.Second)); rule != "" {
			t.Fatalf("take %d: %s", i, rule)
		}
	}
	if wait, rule := l.Take("p", now.Add(90*time.Second)); rule != "hourly" || wait <= 0 {
		t.Fatalf("21st in the hour: %s %v", rule, wait)
	}
	if _, rule := l.Take("someone else", now.Add(90*time.Second)); rule != "" {
		t.Fatal("limits are per person")
	}
	if _, rule := l.Take("p", now.Add(time.Hour+time.Second)); rule != "" {
		t.Fatalf("an hour later: %s", rule)
	}
}

func TestGaragedRefusalPassesThrough(t *testing.T) {
	r := newRig(t)
	r.door.refuse = &garaged.ErrRefused{Code: "forbidden", Message: "not on the list"}
	c, nonce, done := r.open(t)
	c.send(t, r.mom.auth(t, nonce, false, nil))
	c.next(t)
	c.send(t, map[string]any{"t": "cmd", "id": "h-aaaaaaaaaa", "intent": "open"})
	if a := c.next(t); a["ok"] != false || a["code"] != "forbidden" {
		t.Fatalf("got %v", a)
	}
	close(c.in)
	waitDone(t, done)
}

func TestFloodIsDropped(t *testing.T) {
	r := newRig(t)
	c, nonce, done := r.open(t)
	c.send(t, r.mom.auth(t, nonce, false, nil))
	c.next(t)
	for range 12 { // same second on the fake clock: over MaxPerSec
		c.send(t, map[string]any{"t": "status"})
	}
	waitDone(t, done)
}
