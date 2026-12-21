// lan-spike is session 14's throwaway test: can the app, on home Wi-Fi with
// the internet down, open a WebRTC data channel to the Pi with no signalling
// server, and sign a passkey challenge bound to that channel?
//
// It never talks to garaged and can't press anything. It echoes, checks
// passkeys, and logs what each phone reports. Run it by hand, stop it after.
//
//	lan-spike -port 4443 -dir ~/lan-spike
//
// The page is the app's #/lan-spike screen (web/src/screens/LanSpike.tsx).
package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"flag"
	"log"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/SafwanS143/garaged/device/lan/internal/direct"
	"github.com/SafwanS143/garaged/device/lan/internal/passkey"
)

var (
	port    = flag.Int("port", 4443, "UDP port")
	listen  = flag.String("listen", "", "IPv4 address to listen on (default all)")
	dir     = flag.String("dir", "lan-spike", "folder for the identity and the enrolled keys")
	rpID    = flag.String("rpid", "d2kcrt1ymeqae1.cloudfront.net", "the app's host name (passkey relying party)")
	origin  = flag.String("origin", "", "the app's origin (default https://<rpid>)")
	printFP = flag.Bool("print-fingerprint", false, "make the identity if needed, print its fingerprint, and exit")
	trace   = flag.Bool("trace", false, "log every packet")
	allow   = flag.String("allow", "192.168.0.0/16", "source prefix allowed to connect")
)

type msg struct {
	T     string          `json:"t"`
	ID    string          `json:"id,omitempty"`
	SPKI  string          `json:"spki,omitempty"`
	Label string          `json:"label,omitempty"`
	AD    string          `json:"ad,omitempty"`
	CD    string          `json:"cd,omitempty"`
	Sig   string          `json:"sig,omitempty"`
	N     int             `json:"n,omitempty"`
	PN    string          `json:"pn,omitempty"` // a nonce the phone picked (the one-tap flow)
	Data  json.RawMessage `json:"data,omitempty"`
}

type keyStore struct {
	mu   sync.Mutex
	path string
	Keys map[string]struct {
		SPKI  string `json:"spki"`
		Label string `json:"label"`
	} `json:"keys"`
}

func (k *keyStore) load() {
	k.Keys = map[string]struct {
		SPKI  string `json:"spki"`
		Label string `json:"label"`
	}{}
	if b, err := os.ReadFile(k.path); err == nil {
		_ = json.Unmarshal(b, k)
	}
}

func (k *keyStore) add(id, spki, label string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.Keys[id] = struct {
		SPKI  string `json:"spki"`
		Label string `json:"label"`
	}{spki, label}
	b, _ := json.MarshalIndent(k, "", "  ")
	return os.WriteFile(k.path, b, 0o600)
}

func (k *keyStore) get(id string) (string, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	e, ok := k.Keys[id]
	return e.SPKI, ok
}

var b64 = base64.RawURLEncoding

func main() {
	flag.Parse()
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	if *origin == "" {
		*origin = "https://" + *rpID
	}
	prefix := netip.MustParsePrefix(*allow)
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		log.Fatal(err)
	}
	id, err := direct.LoadOrCreateIdentity(filepath.Join(*dir, "identity.pem"))
	if err != nil {
		log.Fatal(err)
	}
	if *printFP {
		os.Stdout.WriteString(id.Fingerprint + "\n")
		return
	}
	keys := &keyStore{path: filepath.Join(*dir, "keys.json")}
	keys.load()

	srv, err := direct.Listen(direct.Config{
		IP:          net.ParseIP(*listen),
		Port:        *port,
		Identity:    id,
		AllowSource: func(a netip.Addr) bool { return prefix.Contains(a) || a.IsLoopback() },
		OnSession:   func(s *direct.Session) { serve(s, id.Fingerprint, keys) },
		Logf:        log.Printf,
		Trace:       *trace,
	})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("lan-spike on udp/%d, rp %s, origin %s, %d keys", *port, *rpID, *origin, len(keys.Keys))
	log.Printf("fingerprint %s", id.Fingerprint)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	srv.Close()
}

func serve(s *direct.Session, piFP string, keys *keyStore) {
	defer s.Close()
	connectMs := s.Opened.Sub(s.Started).Milliseconds()
	log.Printf("[%s] open from %s in %d ms (first STUN check to data channel), phone cert %s", s.ID, s.Remote, connectMs, s.ClientFingerprint)

	nonce := make([]byte, 32)
	_, _ = rand.Read(nonce)
	send := func(v any) {
		b, _ := json.Marshal(v)
		if err := s.Send(b); err != nil {
			log.Printf("[%s] send: %v", s.ID, err)
		}
	}
	send(map[string]any{"t": "hello", "nonce": b64.EncodeToString(nonce), "pi_fp": piFP, "phone_fp": s.ClientFingerprint, "connect_ms": connectMs})

	challenge := passkey.BindChallenge(nonce, piFP, s.ClientFingerprint)
	expect := passkey.Expect{RPID: *rpID, Origin: *origin, Challenge: challenge}
	// The spike gives a person time to read the screen; the real thing
	// allows 5 s from open to a good assertion.
	preAuth := time.NewTimer(90 * time.Second)
	idle := time.NewTimer(10 * time.Minute)
	authed := false
	for {
		select {
		case <-preAuth.C:
			if !authed {
				log.Printf("[%s] no passkey in 90 s: closing", s.ID)
				return
			}
		case <-idle.C:
			log.Printf("[%s] 10 minutes: closing", s.ID)
			return
		case raw, ok := <-s.In:
			if !ok {
				log.Printf("[%s] closed by the phone after %s", s.ID, time.Since(s.Opened).Round(time.Millisecond))
				return
			}
			var m msg
			if json.Unmarshal(raw, &m) != nil {
				log.Printf("[%s] bad message (%d bytes)", s.ID, len(raw))
				return
			}
			switch m.T {
			case "echo":
				send(map[string]any{"t": "echo", "n": m.N})
			case "report":
				log.Printf("[%s] REPORT %s", s.ID, string(m.Data))
			case "enroll":
				// Spike only: anyone on the channel may enroll. The real path
				// takes keys from the cloud allow-list, never from the LAN.
				if _, err := b64.DecodeString(m.SPKI); err != nil || m.ID == "" {
					send(map[string]any{"t": "enrolled", "ok": false})
					continue
				}
				if err := keys.add(m.ID, m.SPKI, m.Label); err != nil {
					log.Printf("[%s] saving key: %v", s.ID, err)
				}
				log.Printf("[%s] enrolled key %s (%s)", s.ID, short(m.ID), m.Label)
				send(map[string]any{"t": "enrolled", "ok": true})
			case "auth":
				e := expect
				if m.PN != "" {
					// One-tap flow: Face ID ran before the channel was up, over a
					// nonce the phone picked. It's bound to the phone's DTLS
					// certificate, whose key never leaves the browser, so only
					// this phone in this session can use it; a nonce seen twice
					// is refused.
					pn, err := b64.DecodeString(m.PN)
					if err != nil || len(pn) != 32 || seen(m.PN) {
						send(map[string]any{"t": "auth", "ok": false, "why": "bad or reused phone nonce"})
						continue
					}
					e.Challenge = passkey.BindChallenge(pn, piFP, s.ClientFingerprint)
				}
				ok, why := check(m, keys, e)
				log.Printf("[%s] passkey %s: ok=%v %s", s.ID, short(m.ID), ok, why)
				if ok {
					authed = true
					s.MarkAuthenticated()
				}
				send(map[string]any{"t": "auth", "ok": ok, "why": why})
			default:
				log.Printf("[%s] unknown message %q", s.ID, m.T)
			}
		}
	}
}

func check(m msg, keys *keyStore, expect passkey.Expect) (bool, string) {
	spkiB64, ok := keys.get(m.ID)
	if !ok {
		return false, "unknown key"
	}
	spki, _ := b64.DecodeString(spkiB64)
	pub, err := passkey.ParseKey(spki)
	if err != nil {
		return false, err.Error()
	}
	var a passkey.Assertion
	var e1, e2, e3 error
	a.CredentialID, _ = b64.DecodeString(m.ID)
	a.AuthenticatorData, e1 = b64.DecodeString(m.AD)
	a.ClientDataJSON, e2 = b64.DecodeString(m.CD)
	a.Signature, e3 = b64.DecodeString(m.Sig)
	if e1 != nil || e2 != nil || e3 != nil {
		return false, "bad encoding"
	}
	if err := passkey.Verify(pub, a, expect); err != nil {
		return false, err.Error()
	}
	return true, ""
}

var (
	seenMu sync.Mutex
	seenPN = map[string]bool{}
)

func seen(pn string) bool {
	seenMu.Lock()
	defer seenMu.Unlock()
	if seenPN[pn] {
		return true
	}
	seenPN[pn] = true
	return false
}

func short(id string) string {
	if len(id) > 10 {
		return id[:10]
	}
	return id
}
