// Package gate is garaged-lan's protocol on an open data channel: nothing
// reaches the door until the phone has proved, with a LAN passkey, who it
// is, over a challenge bound to this one DTLS session.
//
// Phone -> Pi, one JSON object per message:
//
//	{"t":"auth","id":cred,"ad":..,"cd":..,"sig":..,"pn":..}  the passkey assertion
//	{"t":"status"}                                           the door, after auth
//	{"t":"cmd","id":"h-...","intent":"open"}                 a tap, after auth
//
// Pi -> phone:
//
//	{"t":"hello","v":1,"nonce":..}       as soon as the channel opens
//	{"t":"auth","ok":true,"name":..,"status":{..}} or {"t":"auth","ok":false,"code":..,"message":..}
//	{"t":"status",...}  {"t":"ack","id":..,"ok":..,"code":..,"message":..,"state":..}
//
// The challenge the passkey signs is BindChallenge(nonce, Pi fingerprint,
// phone fingerprint). The nonce is either the Pi's from hello, or one the
// phone picked ("pn", 32 random bytes) so Face ID can run before the channel
// is up: one tap, one Face ID. The phone's DTLS key never leaves the browser,
// so an assertion is useless on any other session; a pn is accepted once.
//
// The rules: one try at auth, within AuthTimeout of the channel opening; a
// session lasts at most SessionMax; per person, one command per 3 s and 20 an
// hour (stop is exempt, like the cloud path); messages are small and few.
package gate

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"sync"
	"time"

	"github.com/SafwanS143/garaged/device/lan/internal/acl"
	"github.com/SafwanS143/garaged/device/lan/internal/garaged"
	"github.com/SafwanS143/garaged/device/lan/internal/passkey"
)

// Conn is one open data channel (direct.Session in production).
type Conn interface {
	Messages() <-chan []byte // closes when the channel does
	Send(b []byte) error
	Close()
	MarkAuthenticated()
	PeerFingerprint() string // the phone's DTLS certificate, SDP form
	Label() string           // for logs
}

// ACL is where the allow-list comes from (acl.File in production).
type ACL interface {
	Get() (*acl.List, error)
}

// Door is garaged's LAN socket (garaged.Client in production).
type Door interface {
	Status(ctx context.Context) (garaged.Status, error)
	Command(ctx context.Context, c garaged.Command) (garaged.Result, error)
}

// Gate serves sessions. One Gate for the process; Serve per session.
type Gate struct {
	PiFingerprint string
	ACL           ACL
	Door          Door
	Limits        *Limiter

	AuthTimeout time.Duration // from open to a good assertion; default 5 s
	SessionMax  time.Duration // default 10 min
	MaxMessage  int           // bytes; default 4096
	MaxPerSec   int           // messages per second per session; default 10
	// Linger keeps a session open this long after a refusal, so the reason
	// reaches the phone before the channel closes; default 1 s.
	Linger time.Duration

	Logf func(format string, args ...any)
	Now  func() time.Time

	seenMu sync.Mutex
	seen   map[string]time.Time // phone nonces used, until when to remember them
}

// Codes sent back on a failed auth. The app shows the message.
const (
	CodeBadMessage = "bad_message"
	CodeTimeout    = "timeout"
	CodeUnknownKey = "unknown_key"
	CodeBadPasskey = "bad_passkey"
	CodeRestricted = "restricted"
	CodeNoList     = "no_list"
	CodeStale      = "stale"
	CodeGarage     = "garage_down"
	CodeLimit      = "rate_limited"
)

var cmdID = regexp.MustCompile(`^h-[A-Za-z0-9_-]{8,62}$`)

var intents = map[string]bool{"open": true, "close": true, "stop": true, "press": true}

var b64 = base64.RawURLEncoding

type inMsg struct {
	T             string `json:"t"`
	ID            string `json:"id"`
	AD            string `json:"ad"`
	CD            string `json:"cd"`
	Sig           string `json:"sig"`
	PN            string `json:"pn"`
	Intent        string `json:"intent"`
	ConfirmMotion bool   `json:"confirm_motion"`
}

func (g *Gate) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

func (g *Gate) logf(format string, args ...any) {
	if g.Logf != nil {
		g.Logf(format, args...)
	}
}

// who is the authenticated phone.
type who struct {
	sub, name, key, label string
}

// Serve runs one session until it ends. It closes the Conn.
func (g *Gate) Serve(c Conn) {
	defer c.Close()
	authTimeout := orDur(g.AuthTimeout, 5*time.Second)
	sessionMax := orDur(g.SessionMax, 10*time.Minute)
	maxMsg := orInt(g.MaxMessage, 4096)
	maxPerSec := orInt(g.MaxPerSec, 10)

	nonce := make([]byte, 32)
	_, _ = rand.Read(nonce)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_ = c.Send(b)
	}
	send(map[string]any{"t": "hello", "v": 1, "nonce": b64.EncodeToString(nonce)})

	// A refusal is the last thing sent: give it time to arrive.
	final := func(v any) {
		send(v)
		t := time.NewTimer(orDur(g.Linger, time.Second))
		defer t.Stop()
		for {
			select {
			case <-t.C:
				return
			case _, ok := <-c.Messages():
				if !ok {
					return
				}
			}
		}
	}

	deadline := time.NewTimer(authTimeout)
	defer deadline.Stop()
	var me *who
	window, count := g.now(), 0

	for {
		select {
		case <-deadline.C:
			if me == nil {
				g.logf("lan: [%s] no passkey within %s: closed", c.Label(), authTimeout)
				final(fail(CodeTimeout, "Took too long to check your passkey. Try again."))
			} else {
				g.logf("lan: [%s] %s: session over (%s)", c.Label(), me.name, sessionMax)
			}
			return
		case raw, ok := <-c.Messages():
			if !ok {
				return
			}
			if t := g.now(); t.Sub(window) >= time.Second {
				window, count = t, 0
			}
			count++
			if len(raw) > maxMsg || count > maxPerSec {
				g.logf("lan: [%s] message too big or too many: closed", c.Label())
				return
			}
			var m inMsg
			if err := json.Unmarshal(raw, &m); err != nil {
				g.logf("lan: [%s] not JSON: closed", c.Label())
				return
			}
			if me == nil {
				// Before auth, the only thing a phone may say is auth, once.
				if m.T != "auth" {
					g.logf("lan: [%s] %q before auth: closed", c.Label(), m.T)
					final(fail(CodeBadMessage, "Check your passkey first."))
					return
				}
				w, f := g.auth(c, m, nonce)
				if f != nil {
					final(f)
					return
				}
				me = w
				c.MarkAuthenticated()
				deadline.Reset(sessionMax)
				reply := map[string]any{"t": "auth", "ok": true, "name": me.name, "session_s": sessionMax.Seconds()}
				if st, err := g.Door.Status(context.Background()); err == nil {
					reply["status"] = statusDoc(st)
				}
				send(reply)
				continue
			}
			switch m.T {
			case "status":
				st, err := g.Door.Status(context.Background())
				if err != nil {
					send(map[string]any{"t": "status", "ok": false, "code": CodeGarage, "message": "The garage isn't answering."})
					continue
				}
				doc := statusDoc(st)
				doc["t"], doc["ok"] = "status", true
				send(doc)
			case "cmd":
				send(g.command(c, me, m))
			default:
				g.logf("lan: [%s] unknown message %q: closed", c.Label(), m.T)
				return
			}
		}
	}
}

func (g *Gate) auth(c Conn, m inMsg, nonce []byte) (*who, map[string]any) {
	list, err := g.ACL.Get()
	if errors.Is(err, acl.ErrNoList) {
		g.logf("lan: [%s] refused: no allow-list on the Pi", c.Label())
		return nil, fail(CodeNoList, "Home access isn't set up on the garage yet.")
	}
	if err != nil {
		g.logf("lan: [%s] refused: allow-list unreadable: %v", c.Label(), err)
		return nil, fail(CodeNoList, "The garage can't read its list of people.")
	}
	p, k := list.Find(m.ID)
	if p == nil {
		g.logf("lan: [%s] refused: unknown passkey %s", c.Label(), short(m.ID))
		return nil, fail(CodeUnknownKey, "This phone's home access was turned off. Turn it on again in Settings when you're online.")
	}

	challenge := nonce
	if m.PN != "" {
		pn, err := b64.DecodeString(m.PN)
		if err != nil || len(pn) != 32 {
			g.logf("lan: [%s] refused: bad phone nonce", c.Label())
			return nil, fail(CodeBadPasskey, "That passkey check didn't work. Try again.")
		}
		challenge = pn
	}
	a, err := decodeAssertion(m)
	if err != nil {
		g.logf("lan: [%s] refused: %v", c.Label(), err)
		return nil, fail(CodeBadPasskey, "That passkey check didn't work. Try again.")
	}
	spki, _ := b64.DecodeString(k.SPKI)
	pub, err := passkey.ParseKey(spki)
	if err != nil {
		g.logf("lan: [%s] refused: %s's key %s doesn't parse: %v", c.Label(), p.Name, short(k.ID), err)
		return nil, fail(CodeBadPasskey, "This phone's passkey isn't usable. Turn home access off and on again in Settings.")
	}
	expect := passkey.Expect{
		RPID:      list.RPID,
		Origin:    list.Origin,
		Challenge: passkey.BindChallenge(challenge, g.PiFingerprint, c.PeerFingerprint()),
	}
	if err := passkey.Verify(pub, a, expect); err != nil {
		g.logf("lan: [%s] refused: %s's passkey %s: %v", c.Label(), p.Name, short(k.ID), err)
		return nil, fail(CodeBadPasskey, "That passkey check didn't work. Try again.")
	}
	// Only now, with a good signature, spend the phone nonce: a stranger
	// can't burn someone else's.
	if m.PN != "" && !g.firstUse(m.PN) {
		g.logf("lan: [%s] refused: phone nonce used before", c.Label())
		return nil, fail(CodeBadPasskey, "That passkey check was already used. Try again.")
	}
	if p.Status != "active" {
		g.logf("lan: [%s] refused: %s is %s", c.Label(), p.Name, p.Status)
		return nil, fail(CodeRestricted, "Your garage access is paused. An admin can allow it again.")
	}
	st, err := g.Door.Status(context.Background())
	if err != nil {
		g.logf("lan: [%s] refused: garaged: %v", c.Label(), err)
		return nil, fail(CodeGarage, "The garage isn't answering.")
	}
	if !st.ACL.Fresh {
		g.logf("lan: [%s] refused: allow-list is %.0f s old (max %.0f)", c.Label(), st.ACL.AgeS, st.ACL.MaxAgeS)
		return nil, fail(CodeStale, "The garage hasn't heard from the internet for too long, so home access is off until it does.")
	}
	g.logf("lan: [%s] %s signed in with %s (%s)", c.Label(), p.Name, short(k.ID), k.Label)
	return &who{sub: p.Sub, name: p.Name, key: k.ID, label: k.Label}, nil
}

func (g *Gate) command(c Conn, me *who, m inMsg) map[string]any {
	ack := func(ok bool, code, msg string) map[string]any {
		return map[string]any{"t": "ack", "id": m.ID, "ok": ok, "code": code, "message": msg}
	}
	if !cmdID.MatchString(m.ID) || !intents[m.Intent] {
		return ack(false, "invalid", "that isn't a command the garage knows")
	}
	if m.Intent != "stop" {
		if wait, rule := g.Limits.Take(me.sub, g.now()); rule != "" {
			g.logf("lan: [%s] %s %s refused: %s limit", c.Label(), me.name, m.Intent, rule)
			a := ack(false, CodeLimit, limitMessage(rule))
			a["retry_after_s"] = wait.Seconds()
			return a
		}
	}
	t0 := g.now()
	r, err := g.Door.Command(context.Background(), garaged.Command{
		ID: m.ID, Intent: m.Intent, Person: me.sub, Key: me.key,
		ConfirmMotion: m.ConfirmMotion && m.Intent == "press",
	})
	var ref *garaged.ErrRefused
	if errors.As(err, &ref) {
		g.logf("lan: [%s] %s %s refused by garaged: %s", c.Label(), me.name, m.Intent, ref.Code)
		return ack(false, ref.Code, ref.Message)
	}
	if err != nil {
		g.logf("lan: [%s] %s %s: garaged: %v", c.Label(), me.name, m.Intent, err)
		return ack(false, CodeGarage, "the garage isn't answering")
	}
	took := g.now().Sub(t0)
	g.logf("lan: [%s] %s %s %s: %s (%s, relay after %.0f ms)", c.Label(), me.name, m.Intent, m.ID, r.Code, took.Round(time.Millisecond), r.RelayMS)
	a := ack(r.OK, r.Code, r.Message)
	a["state"] = r.State
	if r.RelayMS > 0 {
		a["relay_ms"] = r.RelayMS
	}
	a["took_ms"] = float64(took.Microseconds()) / 1000
	return a
}

// firstUse records a phone nonce; false if it was seen in the last hour.
func (g *Gate) firstUse(pn string) bool {
	g.seenMu.Lock()
	defer g.seenMu.Unlock()
	now := g.now()
	if g.seen == nil {
		g.seen = map[string]time.Time{}
	}
	for k, until := range g.seen {
		if now.After(until) {
			delete(g.seen, k)
		}
	}
	if _, ok := g.seen[pn]; ok {
		return false
	}
	// A session ends within SessionMax and its DTLS key with it; an hour is
	// well past any use of this nonce.
	g.seen[pn] = now.Add(time.Hour)
	return true
}

func decodeAssertion(m inMsg) (passkey.Assertion, error) {
	var a passkey.Assertion
	var err error
	if a.CredentialID, err = b64.DecodeString(m.ID); err != nil || len(a.CredentialID) == 0 {
		return a, errors.New("bad credential id")
	}
	if a.AuthenticatorData, err = b64.DecodeString(m.AD); err != nil {
		return a, errors.New("bad authenticator data")
	}
	if a.ClientDataJSON, err = b64.DecodeString(m.CD); err != nil {
		return a, errors.New("bad client data")
	}
	if a.Signature, err = b64.DecodeString(m.Sig); err != nil {
		return a, errors.New("bad signature encoding")
	}
	return a, nil
}

func statusDoc(st garaged.Status) map[string]any {
	return map[string]any{
		"state": st.State, "state_since": st.StateSince, "source": st.Source, "reason": st.Reason,
		"close_paused": st.ClosePaused, "cloud": st.Cloud,
	}
}

func fail(code, message string) map[string]any {
	return map[string]any{"t": "auth", "ok": false, "code": code, "message": message}
}

func limitMessage(rule string) string {
	if rule == "hourly" {
		return "too many taps this hour; try again later"
	}
	return "one tap every few seconds; try again in a moment"
}

func short(id string) string {
	if len(id) > 10 {
		return id[:10]
	}
	return id
}

func orDur(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

func orInt(n, def int) int {
	if n > 0 {
		return n
	}
	return def
}

// Limiter is the cloud path's rate limit, per person: one command per
// Cooldown and HourlyMax in any hour. In memory: a restart forgets it, and
// garaged's own 3 s cooldown still holds across both paths.
type Limiter struct {
	Cooldown  time.Duration // default 3 s
	HourlyMax int           // default 20

	mu   sync.Mutex
	used map[string][]time.Time
}

// Take spends a slot for person at now, or says which rule is in the way
// ("cooldown" or "hourly") and how long until it isn't.
func (l *Limiter) Take(person string, now time.Time) (time.Duration, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cooldown := orDur(l.Cooldown, 3*time.Second)
	hourly := orInt(l.HourlyMax, 20)
	if l.used == nil {
		l.used = map[string][]time.Time{}
	}
	keep := l.used[person][:0]
	for _, t := range l.used[person] {
		if now.Sub(t) < time.Hour {
			keep = append(keep, t)
		}
	}
	l.used[person] = keep
	if n := len(keep); n > 0 && now.Sub(keep[n-1]) < cooldown {
		return cooldown - now.Sub(keep[n-1]), "cooldown"
	}
	if len(keep) >= hourly {
		return time.Hour - now.Sub(keep[0]), "hourly"
	}
	l.used[person] = append(keep, now)
	return 0, ""
}
