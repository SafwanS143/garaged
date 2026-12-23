package direct

import (
	"crypto/rand"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/stun/v4"
	"github.com/pion/webrtc/v4"
)

// phoneAnswer builds the Pi's answer the way the app does
// (web/src/lan/direct.ts answerSdp).
func phoneAnswer(ip string, port int, fp, ufrag string) string {
	return strings.Join([]string{
		"v=0",
		"o=- 0 0 IN IP4 " + ip,
		"s=-",
		"t=0 0",
		"a=ice-lite",
		"a=group:BUNDLE 0",
		fmt.Sprintf("m=application %d UDP/DTLS/SCTP webrtc-datachannel", port),
		"c=IN IP4 " + ip,
		"a=mid:0",
		"a=setup:passive",
		"a=ice-ufrag:" + ufrag,
		"a=ice-pwd:" + ufrag,
		"a=fingerprint:sha-256 " + fp,
		"a=sctp-port:5000",
		"a=max-message-size:65536",
		fmt.Sprintf("a=candidate:1 1 udp 2130706431 %s %d typ host", ip, port),
		"a=end-of-candidates",
		"",
	}, "\r\n")
}

func randomUfrag() string {
	const abc = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = abc[int(b[i])%len(abc)]
	}
	return string(b)
}

type phone struct {
	pc *webrtc.PeerConnection
	dc *webrtc.DataChannel
	in chan string
}

// dial connects like the app: offer, a home-made answer, a negotiated channel.
func dial(t *testing.T, port int, fp string) (*phone, error) {
	t.Helper()
	var se webrtc.SettingEngine
	se.SetIncludeLoopbackCandidate(true)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { pc.Close() })
	negotiated, id := true, uint16(0)
	dc, err := pc.CreateDataChannel("garage", &webrtc.DataChannelInit{Negotiated: &negotiated, ID: &id})
	if err != nil {
		return nil, err
	}
	p := &phone{pc: pc, dc: dc, in: make(chan string, 8)}
	open := make(chan struct{})
	dc.OnOpen(func() { close(open) })
	dc.OnMessage(func(m webrtc.DataChannelMessage) { p.in <- string(m.Data) })
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return nil, err
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		return nil, err
	}
	answer := phoneAnswer("127.0.0.1", port, fp, randomUfrag())
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		return nil, err
	}
	select {
	case <-open:
		return p, nil
	case <-time.After(5 * time.Second):
		return nil, fmt.Errorf("data channel didn't open")
	}
}

func freePort(t *testing.T) int {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

func newServer(t *testing.T, cfg Config) (*Server, *Identity) {
	t.Helper()
	id, err := LoadOrCreateIdentity(filepath.Join(t.TempDir(), "id.pem"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Identity = id
	if cfg.Port == 0 {
		cfg.Port = freePort(t)
	}
	s, err := Listen(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, id
}

func TestEchoAndFingerprints(t *testing.T) {
	sessions := make(chan *Session, 1)
	srv, id := newServer(t, Config{OnSession: func(s *Session) {
		sessions <- s
		for m := range s.In {
			_ = s.Send(append([]byte("echo:"), m...))
		}
	}})
	p, err := dial(t, srv.cfg.Port, id.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	s := <-sessions
	// The Pi sees the phone's own certificate: the one in the phone's offer.
	m := regexp.MustCompile(`a=fingerprint:sha-256 ([0-9A-F:]+)`).FindStringSubmatch(p.pc.LocalDescription().SDP)
	if m == nil || m[1] != s.ClientFingerprint {
		t.Fatalf("phone fingerprint %q, Pi saw %q", m, s.ClientFingerprint)
	}
	if err := p.dc.SendText("hi"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-p.in:
		if got != "echo:hi" {
			t.Fatalf("got %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no echo")
	}
	if total, pending := srv.Counts(); total != 1 || pending != 1 {
		t.Fatalf("counts %d/%d", total, pending)
	}
	s.MarkAuthenticated()
	if _, pending := srv.Counts(); pending != 0 {
		t.Fatal("still pending")
	}
}

func TestWrongFingerprintFails(t *testing.T) {
	srv, _ := newServer(t, Config{OnSession: func(s *Session) {}})
	other, err := LoadOrCreateIdentity(filepath.Join(t.TempDir(), "other.pem"))
	if err != nil {
		t.Fatal(err)
	}
	// The phone pinned some other certificate: DTLS must not complete.
	if _, err := dial(t, srv.cfg.Port, other.Fingerprint); err == nil {
		t.Fatal("connected to a Pi with the wrong certificate")
	}
}

func TestPendingCap(t *testing.T) {
	srv, id := newServer(t, Config{MaxPending: 2, OnSession: func(s *Session) { <-s.Done() }})
	for i := 0; i < 2; i++ {
		if _, err := dial(t, srv.cfg.Port, id.Fingerprint); err != nil {
			t.Fatalf("phone %d: %v", i, err)
		}
	}
	if _, err := dial(t, srv.cfg.Port, id.Fingerprint); err == nil {
		t.Fatal("a third unauthenticated phone got in")
	}
}

func TestSourceFilter(t *testing.T) {
	srv, id := newServer(t, Config{
		// An allow-list, like garaged-lan's own (home subnets only), that no
		// address here is on. ("Not loopback" let a test phone in on Linux:
		// it also sends to 127.0.0.1 from the machine's other addresses.)
		AllowSource: func(a netip.Addr) bool { return netip.MustParsePrefix("192.0.2.0/24").Contains(a) },
		OnSession:   func(s *Session) {},
	})
	if _, err := dial(t, srv.cfg.Port, id.Fingerprint); err == nil {
		t.Fatal("a refused source connected")
	}
}

func TestIdentityIsStable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id.pem")
	a, err := LoadOrCreateIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadOrCreateIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	if a.Fingerprint != b.Fingerprint || len(a.Fingerprint) != 95 {
		t.Fatalf("%s vs %s", a.Fingerprint, b.Fingerprint)
	}
}

func TestValidUfrag(t *testing.T) {
	for _, u := range []string{"short", "has space in it xxxxxxxxxxx", "newline\r\na=evil:xxxxxxxxxxxxx", strings.Repeat("a", 65)} {
		if validUfrag(u, 22) {
			t.Errorf("accepted %q", u)
		}
	}
	if !validUfrag(randomUfrag(), 22) {
		t.Error("refused a good ufrag")
	}
}

// A refused phone retries its STUN check many times a second, and a flood
// can send far more: the log gets one line per address per refusalLogEvery.
func TestRefusalsAreLoggedSparingly(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	srv, _ := newServer(t, Config{
		AllowSource: func(netip.Addr) bool { return false },
		OnSession:   func(s *Session) {},
		Logf: func(f string, a ...any) {
			mu.Lock()
			lines = append(lines, fmt.Sprintf(f, a...))
			mu.Unlock()
		},
	})
	c, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: srv.cfg.Port})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := 0; i < 200; i++ {
		m, err := stun.Build(stun.TransactionID, stun.BindingRequest, stun.NewUsername(randomUfrag()+":"+randomUfrag()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write(m.Raw); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	refused := 0
	for _, l := range lines {
		if strings.Contains(l, "refused new session") {
			refused++
		}
	}
	if refused != 1 {
		t.Fatalf("200 refused checks logged %d times, want 1: %q", refused, lines)
	}
}
