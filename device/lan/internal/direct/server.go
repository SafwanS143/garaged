// Package direct accepts WebRTC data channels from browsers on the home
// network with no signalling server: the "WebRTC Direct" pattern from libp2p,
// in its no-munging form.
//
// The phone already knows the Pi's LAN address, UDP port and certificate
// fingerprint (cached while online). It makes an ordinary offer, picks a
// random ICE ufrag for the Pi, and builds the Pi's answer itself from those
// facts, with the ufrag also used as the Pi's ICE password. Its first STUN
// binding request then carries USERNAME "<pi ufrag>:<phone ufrag>", which is
// everything the Pi needs: it makes a peer connection with that ufrag and
// password, feeds it a stand-in for the phone's offer carrying the phone's
// ufrag, and answers as an ICE-lite, DTLS-server peer. ICE-lite never sends
// its own checks, so the phone's real ICE password is never needed.
//
// Nothing here authenticates the phone: the DTLS fingerprint check is turned
// off on the Pi's side, because the phone's certificate is new each time.
// The layer above binds both fingerprints into a passkey challenge.
package direct

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
	"github.com/pion/webrtc/v4"
)

// Config sets up a Server.
type Config struct {
	// IP to listen on; nil means every IPv4 address.
	IP       net.IP
	Port     int
	Identity *Identity
	// MaxPending caps sessions that haven't called MarkAuthenticated;
	// MaxSessions caps all of them. A new phone over either cap gets no
	// answer to its STUN check, so its connect times out.
	MaxPending  int
	MaxSessions int
	// NewPerSource caps new sessions per source address per minute.
	NewPerSource int
	// AllowSource filters sources (e.g. the home subnet); nil allows all.
	AllowSource func(netip.Addr) bool
	// OpenTimeout closes a session whose data channel isn't open by then.
	OpenTimeout time.Duration
	// OnSession runs in its own goroutine once a data channel is open.
	OnSession func(*Session)
	Logf      func(format string, args ...any)
	// Trace logs every packet (debugging only).
	Trace bool
}

// Server is the UDP listener and its sessions.
type Server struct {
	cfg  Config
	conn *net.UDPConn
	// mux is set once, just after it starts reading: the reader may see a
	// packet first, and drops it (the phone's STUN retries cover it).
	mux      atomic.Pointer[ice.UDPMuxDefault]
	mu       sync.Mutex
	sessions map[string]*Session // by the Pi-side ufrag the phone picked
	recent   map[netip.Addr][]time.Time
	// refusedLogged: when each address's last refusal was logged. A refused
	// phone (or a flood) retries its STUN check many times a second.
	refusedLogged map[netip.Addr]time.Time
	closed        atomic.Bool
}

// refusalLogEvery is how often one address's refusals are logged.
const refusalLogEvery = 10 * time.Second

// Listen starts the server on cfg.Port (all IPv4 addresses).
func Listen(cfg Config) (*Server, error) {
	if cfg.Identity == nil {
		return nil, errors.New("direct: no identity")
	}
	if cfg.MaxPending <= 0 {
		cfg.MaxPending = 3
	}
	if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = 8
	}
	if cfg.NewPerSource <= 0 {
		cfg.NewPerSource = 10
	}
	if cfg.OpenTimeout <= 0 {
		cfg.OpenTimeout = 10 * time.Second
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: cfg.IP, Port: cfg.Port})
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg:      cfg,
		conn:     conn,
		sessions: map[string]*Session{},
		recent:   map[netip.Addr][]time.Time{},

		refusedLogged: map[netip.Addr]time.Time{},
	}
	s.mux.Store(ice.NewUDPMuxDefault(ice.UDPMuxParams{UDPConn: &sniffConn{UDPConn: conn, s: s}}))
	return s, nil
}

// Close stops the listener and every session.
func (s *Server) Close() error {
	s.closed.Store(true)
	s.mu.Lock()
	all := make([]*Session, 0, len(s.sessions))
	for _, x := range s.sessions {
		all = append(all, x)
	}
	s.mu.Unlock()
	for _, x := range all {
		x.Close()
	}
	return s.mux.Load().Close()
}

// Counts reports the sessions now open: all, and those not yet authenticated.
func (s *Server) Counts() (total, pending int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.sessions {
		total++
		if !x.authenticated.Load() {
			pending++
		}
	}
	return
}

// sniffConn sits under the ICE mux. A STUN check for a ufrag the mux doesn't
// know yet makes its session first, so the mux can route that same packet:
// no check is dropped, which saves a retransmit (~250 ms) on every connect.
type sniffConn struct {
	*net.UDPConn
	s *Server
}

func (c *sniffConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, addr, err := c.UDPConn.ReadFrom(p)
	if err == nil && c.s.cfg.Trace {
		c.s.cfg.Logf("lan: %d bytes from %s (stun %v)", n, addr, stun.IsMessage(p[:n]))
	}
	if err == nil {
		if ua, ok := addr.(*net.UDPAddr); ok {
			c.s.inspect(p[:n], ua.AddrPort())
		}
	}
	return n, addr, err
}

// ufrags the phone may pick: ICE characters only (they go into SDP, so this
// is also what keeps a crafted USERNAME out of it), and long enough to double
// as a password (RFC 8839: at least 22 characters).
func validUfrag(u string, min int) bool {
	if len(u) < min || len(u) > 64 {
		return false
	}
	for _, r := range u {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '+' || r == '/') {
			return false
		}
	}
	return true
}

func (s *Server) inspect(pkt []byte, from netip.AddrPort) {
	if s.closed.Load() || s.mux.Load() == nil || !stun.IsMessage(pkt) {
		// Before the mux is stored, a session would get none, and Pion would
		// then open its own sockets, outside the caps and the source filter.
		return
	}
	m := &stun.Message{Raw: append([]byte{}, pkt...)}
	if m.Decode() != nil || m.Type != stun.BindingRequest {
		return
	}
	user, err := m.Get(stun.AttrUsername)
	if err != nil {
		return
	}
	piUfrag, phoneUfrag, ok := strings.Cut(string(user), ":")
	if !ok || !validUfrag(piUfrag, 22) || !validUfrag(phoneUfrag, 4) {
		if s.cfg.Trace {
			s.cfg.Logf("lan: ignored STUN USERNAME %q", user)
		}
		return
	}
	addr := from.Addr().Unmap()

	s.mu.Lock()
	if _, known := s.sessions[piUfrag]; known {
		s.mu.Unlock()
		return
	}
	if reason := s.admitLocked(addr); reason != "" {
		now := time.Now()
		logIt := now.Sub(s.refusedLogged[addr]) >= refusalLogEvery
		if logIt {
			s.refusedLogged[addr] = now
			for a, t := range s.refusedLogged { // forget old ones
				if now.Sub(t) > time.Minute {
					delete(s.refusedLogged, a)
				}
			}
		}
		s.mu.Unlock()
		if logIt {
			s.cfg.Logf("lan: refused new session from %s: %s (logged once per %s)", addr, reason, refusalLogEvery)
		}
		return
	}
	sess := &Session{
		ID:      piUfrag[:8],
		Remote:  from,
		Started: time.Now(),
		In:      make(chan []byte, 16),
		done:    make(chan struct{}),
		opened:  make(chan struct{}),
		server:  s,
		ufrag:   piUfrag,
	}
	s.sessions[piUfrag] = sess
	s.mu.Unlock()

	if err := sess.start(phoneUfrag); err != nil {
		s.cfg.Logf("lan: session %s from %s: %v", sess.ID, from, err)
		sess.Close()
	}
}

// admitLocked applies the source filter and the caps; "" means admit.
func (s *Server) admitLocked(addr netip.Addr) string {
	if s.cfg.AllowSource != nil && !s.cfg.AllowSource(addr) {
		return "source not allowed"
	}
	total, pending := 0, 0
	for _, x := range s.sessions {
		total++
		if !x.authenticated.Load() {
			pending++
		}
	}
	if total >= s.cfg.MaxSessions {
		return "too many sessions"
	}
	if pending >= s.cfg.MaxPending {
		return "too many unauthenticated sessions"
	}
	now := time.Now()
	keep := s.recent[addr][:0]
	for _, t := range s.recent[addr] {
		if now.Sub(t) < time.Minute {
			keep = append(keep, t)
		}
	}
	if len(keep) >= s.cfg.NewPerSource {
		s.recent[addr] = keep
		return "too many new sessions from this address"
	}
	s.recent[addr] = append(keep, now)
	for a, ts := range s.recent { // forget quiet sources
		if len(ts) == 0 || now.Sub(ts[len(ts)-1]) > time.Minute {
			delete(s.recent, a)
		}
	}
	return ""
}

// Session is one phone's data channel.
type Session struct {
	ID      string // first 8 characters of the ufrag, for logs
	Remote  netip.AddrPort
	Started time.Time // the first STUN check
	Opened  time.Time // the data channel opened
	// ClientFingerprint is the phone's DTLS certificate, SDP form.
	ClientFingerprint string
	// In carries the phone's messages; it closes with the session.
	In chan []byte

	server        *Server
	ufrag         string
	pc            *webrtc.PeerConnection
	dc            *webrtc.DataChannel
	authenticated atomic.Bool
	closeOnce     sync.Once
	done          chan struct{}
	opened        chan struct{}
	inMu          sync.Mutex
}

// Open is closed once the data channel is open (Opened and
// ClientFingerprint are set by then).
func (x *Session) Open() <-chan struct{} { return x.opened }

// Done is closed when the session ends.
func (x *Session) Done() <-chan struct{} { return x.done }

// Messages is In (for package gate's Conn).
func (x *Session) Messages() <-chan []byte { return x.In }

// PeerFingerprint is the phone's DTLS certificate fingerprint.
func (x *Session) PeerFingerprint() string { return x.ClientFingerprint }

// Label names the session in logs: its id and the phone's address.
func (x *Session) Label() string { return x.ID + " " + x.Remote.Addr().String() }

// MarkAuthenticated moves the session out of the pre-auth cap.
func (x *Session) MarkAuthenticated() { x.authenticated.Store(true) }

// Send writes one message to the phone.
func (x *Session) Send(b []byte) error {
	if x.dc == nil {
		return errors.New("not open")
	}
	return x.dc.Send(b)
}

// Close ends the session; safe to call more than once.
func (x *Session) Close() {
	x.closeOnce.Do(func() {
		if x.server.cfg.Trace {
			x.server.cfg.Logf("lan: session %s closed after %s", x.ID, time.Since(x.Started).Round(time.Millisecond))
		}
		close(x.done)
		x.server.mu.Lock()
		delete(x.server.sessions, x.ufrag)
		x.server.mu.Unlock()
		if x.pc != nil {
			_ = x.pc.Close()
		}
		x.inMu.Lock()
		close(x.In)
		x.inMu.Unlock()
	})
}

const (
	// Stand-ins in the phone's offer. ICE-lite never uses the phone's
	// password, and the fingerprint check is off (see the package comment).
	placeholderPwd = "unusedunusedunusedunused"
	placeholderFP  = "00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00"
)

// phoneOffer is what the phone would have sent, rebuilt from its ufrag.
func phoneOffer(phoneUfrag string) string {
	return strings.Join([]string{
		"v=0",
		"o=- 0 0 IN IP4 0.0.0.0",
		"s=-",
		"t=0 0",
		"a=group:BUNDLE 0",
		"m=application 9 UDP/DTLS/SCTP webrtc-datachannel",
		"c=IN IP4 0.0.0.0",
		"a=mid:0",
		"a=ice-ufrag:" + phoneUfrag,
		"a=ice-pwd:" + placeholderPwd,
		"a=fingerprint:sha-256 " + placeholderFP,
		"a=setup:actpass",
		"a=sctp-port:5000",
		"a=max-message-size:65536",
		"",
	}, "\r\n")
}

func (x *Session) start(phoneUfrag string) error {
	s := x.server
	var se webrtc.SettingEngine
	se.SetLite(true)
	se.SetICEUDPMux(s.mux.Load())
	se.SetICECredentials(x.ufrag, x.ufrag)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled) // avahi owns 5353
	if s.cfg.IP != nil && s.cfg.IP.IsLoopback() {
		// Tests on one machine: the mux learns a ufrag only from a gathered
		// candidate, and Pion skips loopback ones unless told.
		se.SetIncludeLoopbackCandidate(true)
	}
	se.DisableCertificateFingerprintVerification(true)
	if err := se.SetAnsweringDTLSRole(webrtc.DTLSRoleServer); err != nil { // the phone's answer says setup:passive
		return err
	}
	se.SetICETimeouts(5*time.Second, 10*time.Second, 2*time.Second)
	api := webrtc.NewAPI(webrtc.WithSettingEngine(se))

	pc, err := api.NewPeerConnection(webrtc.Configuration{Certificates: []webrtc.Certificate{s.cfg.Identity.Cert}})
	if err != nil {
		return err
	}
	x.pc = pc
	negotiated, id := true, uint16(0)
	dc, err := pc.CreateDataChannel("garage", &webrtc.DataChannelInit{Negotiated: &negotiated, ID: &id})
	if err != nil {
		return err
	}
	x.dc = dc
	dc.OnOpen(func() {
		x.Opened = time.Now()
		if t := pc.SCTP().Transport(); t != nil {
			if der := t.GetRemoteCertificate(); len(der) > 0 {
				x.ClientFingerprint = Fingerprint(der)
			}
		}
		close(x.opened)
		if s.cfg.OnSession != nil {
			go s.cfg.OnSession(x)
		}
	})
	dc.OnMessage(func(m webrtc.DataChannelMessage) {
		x.inMu.Lock()
		defer x.inMu.Unlock()
		select {
		case <-x.done: // In is closed (or about to be): never send on it
			return
		default:
		}
		select {
		case x.In <- m.Data:
		default:
			go x.Close() // a phone that floods us is dropped
		}
	})
	dc.OnClose(func() { go x.Close() })
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		if st == webrtc.PeerConnectionStateFailed || st == webrtc.PeerConnectionStateClosed || st == webrtc.PeerConnectionStateDisconnected {
			go x.Close()
		}
	})

	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: phoneOffer(phoneUfrag)}); err != nil {
		return fmt.Errorf("remote description: %w", err)
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		return err
	}
	// The mux learns the ufrag while gathering; wait so it can route the
	// packet that made this session.
	select {
	case <-gathered:
	case <-time.After(2 * time.Second):
		return errors.New("gathering took too long")
	}
	time.AfterFunc(s.cfg.OpenTimeout, func() {
		select {
		case <-x.opened:
		default:
			x.Close()
		}
	})
	return nil
}
