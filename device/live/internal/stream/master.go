package stream

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	"github.com/SafwanS143/garaged/device/live/internal/kvs"
)

// MaxViewers is how many phones can watch at once. Each gets its own copy of
// the stream (~1-1.5 Mbit/s) from the Pi; KVS allows 10 per channel.
const MaxViewers = 5

// H264Fmtp is the only codec offered: constrained baseline, which is what
// libx264's ultrafast preset makes and what every phone browser decodes.
const H264Fmtp = "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"

// Master is the Pi's end: the channel's master. It answers each viewer's
// offer with a peer connection that carries the camera stream.
type Master struct {
	AWS     aws.Config // credentials from the IoT credentials provider
	Channel string     // signalling channel name
	Cache   string     // file to keep the channel's ARN and endpoints in ("" = none)
	// ForgetCredentials drops cached AWS credentials (nil: nothing cached).
	ForgetCredentials func()
	Log               *slog.Logger
	Event             func(name string, fields map[string]any) // to garaged (stdout)

	api *webrtc.API

	mu       sync.Mutex
	conn     *kvs.Conn
	ch       *kvs.Channel
	peers    map[string]*peer
	pending  map[string][]webrtc.ICECandidateInit // candidates that came before their offer
	ice      []kvs.ICEServer
	iceUntil time.Time

	lastKeyReq atomic.Int64 // unix ms
	connected  atomic.Int32

	credsTook, resolveTook time.Duration // startup timings, for the log
}

type peer struct {
	id        string
	pc        *webrtc.PeerConnection
	track     *webrtc.TrackLocalStaticSample
	offer     string
	connected atomic.Bool
	started   bool // writer goroutine only: has had its first keyframe
	closed    atomic.Bool
}

// Init builds the WebRTC stack: H.264 only, NACK/RTCP interceptors, and IPv4
// only (the Pi has no IPv6 route).
func (m *Master) Init() error {
	me := &webrtc.MediaEngine{}
	fb := []webrtc.RTCPFeedback{{Type: "goog-remb"}, {Type: "ccm", Parameter: "fir"}, {Type: "nack"}, {Type: "nack", Parameter: "pli"}}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: H264Fmtp, RTCPFeedback: fb},
		PayloadType:        102,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		return err
	}
	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(me, ir); err != nil {
		return err
	}
	se := webrtc.SettingEngine{}
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeTCP4})
	// Only the real network: the Pi's Tailscale address (admin SSH) and
	// Docker bridges (Fleetwright, off) are no use to a phone and shouldn't
	// be handed to every viewer.
	se.SetInterfaceFilter(UsableInterface)
	// Notice a phone that went away within ~10 s instead of the default 30.
	se.SetICETimeouts(4*time.Second, 10*time.Second, 2*time.Second)
	m.api = webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithInterceptorRegistry(ir), webrtc.WithSettingEngine(se))
	m.peers = map[string]*peer{}
	m.pending = map[string][]webrtc.ICECandidateInit{}
	return nil
}

// Run stays connected to the signalling channel, reconnecting when the
// service asks (GO_AWAY, the 1-hour connection limit) or the network drops,
// until ctx is done.
func (m *Master) Run(ctx context.Context) error {
	t0 := time.Now()
	if _, err := m.AWS.Credentials.Retrieve(ctx); err != nil {
		m.Log.Warn("AWS credentials failed (will retry)", "err", err)
	}
	m.credsTook = time.Since(t0)

	// The channel's ARN and endpoints don't change: use the copy from last
	// time (saves ~0.6 s on every start) and check it in the background.
	ch := loadChannel(m.Cache, m.Channel, m.AWS.Region)
	fromCache := ch != nil
	if fromCache {
		cached := *ch // a copy: the loop below replaces ch if the cache is stale
		go func() {
			if fresh, err := kvs.Resolve(ctx, m.AWS, m.Channel, kvs.Master); err == nil && *fresh != cached {
				m.Log.Info("signalling channel endpoints changed; updating the cache")
				saveChannel(m.Cache, fresh)
			}
		}()
	} else if ch = m.resolve(ctx); ch == nil {
		return ctx.Err()
	}
	m.resolveTook = time.Since(t0) - m.credsTook
	m.mu.Lock()
	m.ch = ch
	m.mu.Unlock()
	go m.iceServers(ctx) // warm the TURN credentials for the first viewer

	ready := false
	for backoff := time.Second; ctx.Err() == nil; {
		start := time.Now()
		err := m.session(ctx, ch, func() {
			if !ready {
				ready = true
				m.Event("ready", nil)
			}
		})
		if ctx.Err() != nil {
			break
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		if !ready && m.ForgetCredentials != nil {
			m.ForgetCredentials() // in case the cached ones stopped working
		}
		if !ready && fromCache {
			// Maybe the channel was recreated: look it up properly.
			fromCache = false
			if ch = m.resolve(ctx); ch == nil {
				break
			}
			m.mu.Lock()
			m.ch, m.iceUntil = ch, time.Time{}
			m.mu.Unlock()
			continue
		}
		m.Log.Info("signalling connection ended; reconnecting", "err", err, "in", backoff)
		if !sleep(ctx, backoff) {
			break
		}
		backoff = min(backoff*2, 30*time.Second)
	}
	m.closeAll()
	return ctx.Err()
}

// resolve looks the channel up (retrying until ctx is done) and caches it.
func (m *Master) resolve(ctx context.Context) *kvs.Channel {
	for backoff := time.Second; ; backoff = min(backoff*2, 30*time.Second) {
		ch, err := kvs.Resolve(ctx, m.AWS, m.Channel, kvs.Master)
		if err == nil {
			saveChannel(m.Cache, ch)
			return ch
		}
		m.Log.Warn("signalling channel lookup failed", "err", err)
		if !sleep(ctx, backoff) {
			return nil
		}
	}
}

// session is one signalling connection, until it drops or GO_AWAY.
func (m *Master) session(ctx context.Context, ch *kvs.Channel, onReady func()) error {
	creds, err := m.AWS.Credentials.Retrieve(ctx)
	if err != nil {
		return err
	}
	url, err := kvs.SignedURL(ctx, creds, ch, "", 5*time.Minute, time.Now())
	if err != nil {
		return err
	}
	t0 := time.Now()
	conn, err := kvs.Dial(ctx, url, kvs.Dial4)
	if err != nil {
		return err
	}
	dialTook := time.Since(t0)
	m.mu.Lock()
	m.conn = conn
	m.mu.Unlock()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	defer conn.Close()
	m.Log.Info("connected to signalling channel", "channel", ch.Name,
		"creds_ms", m.credsTook.Milliseconds(), "lookup_ms", m.resolveTook.Milliseconds(), "connect_ms", dialTook.Milliseconds())
	onReady()

	for {
		msg, err := conn.Receive()
		if err != nil {
			return err
		}
		switch msg.Type {
		case kvs.SDPOffer:
			m.onOffer(ctx, msg.SenderID, msg.Payload)
		case kvs.ICECandidate:
			m.onCandidate(msg.SenderID, msg.Payload)
		case kvs.GoAway:
			return errors.New("service sent GO_AWAY")
		case kvs.ReconnectICEServer:
			m.mu.Lock()
			m.iceUntil = time.Time{} // fetch fresh TURN servers for the next viewer
			m.mu.Unlock()
		case kvs.StatusResponse:
			m.Log.Warn("signalling error", "status", msg.Status)
		}
	}
}

// send goes over the current signalling connection.
func (m *Master) send(action, recipient string, payload any) {
	m.mu.Lock()
	conn := m.conn
	m.mu.Unlock()
	if conn == nil {
		return
	}
	if err := conn.Send(action, recipient, payload); err != nil {
		m.Log.Warn("signalling send failed", "action", action, "err", err)
	}
}

// iceServers returns STUN + TURN servers, refetched when the TURN
// credentials (5 minutes) are close to expiring.
func (m *Master) iceServers(ctx context.Context) []webrtc.ICEServer {
	m.mu.Lock()
	servers, until, ch := m.ice, m.iceUntil, m.ch
	m.mu.Unlock()
	if servers == nil || time.Now().After(until) {
		s, ttl, err := kvs.ICEServers(ctx, m.AWS, ch, "")
		if err != nil {
			m.Log.Warn("couldn't get TURN servers; STUN only", "err", err)
			s = []kvs.ICEServer{{URLs: []string{kvs.STUN(ch.Region)}}}
			ttl = 0
		}
		servers = s
		m.mu.Lock()
		m.ice, m.iceUntil = s, time.Now().Add(ttl-time.Minute)
		m.mu.Unlock()
	}
	out := make([]webrtc.ICEServer, 0, len(servers))
	for _, s := range servers {
		out = append(out, webrtc.ICEServer{URLs: s.URLs, Username: s.Username, Credential: s.Credential})
	}
	return out
}

func (m *Master) onOffer(ctx context.Context, viewer string, payload []byte) {
	var offer webrtc.SessionDescription
	if err := json.Unmarshal(payload, &offer); err != nil || offer.Type != webrtc.SDPTypeOffer || viewer == "" {
		m.Log.Warn("ignored a bad offer", "viewer", viewer)
		return
	}
	m.mu.Lock()
	old := m.peers[viewer]
	if old != nil && SameSession(old.offer, offer.SDP) {
		m.mu.Unlock()
		return // the phone re-sent its offer while we were starting; already answered
	}
	if old == nil && len(m.peers) >= MaxViewers {
		m.mu.Unlock()
		m.Log.Warn("too many viewers; ignored an offer", "viewer", viewer)
		return
	}
	m.mu.Unlock()
	if old != nil {
		m.drop(old) // the same phone reconnecting
	}

	pc, err := m.api.NewPeerConnection(webrtc.Configuration{ICEServers: m.iceServers(ctx)})
	if err != nil {
		m.Log.Error("peer connection", "err", err)
		return
	}
	track, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: H264Fmtp}, "video", "garage")
	if err != nil {
		pc.Close()
		return
	}
	sender, err := pc.AddTrack(track)
	if err != nil {
		pc.Close()
		return
	}
	p := &peer{id: viewer, pc: pc, track: track, offer: offer.SDP}
	go m.readRTCP(sender)

	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			m.send("ICE_CANDIDATE", viewer, c.ToJSON())
		}
	})
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		m.Log.Info("viewer connection", "viewer", viewer, "state", s.String())
		switch s {
		case webrtc.PeerConnectionStateConnected:
			if p.connected.CompareAndSwap(false, true) {
				m.connected.Add(1)
				m.peersChanged()
				m.requestKeyframe(true)
				m.logRoute(p)
			}
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			m.drop(p)
		}
	})

	if err := pc.SetRemoteDescription(offer); err != nil {
		m.Log.Warn("bad offer from viewer", "viewer", viewer, "err", err)
		pc.Close()
		return
	}
	answer, err := pc.CreateAnswer(nil)
	if err == nil {
		err = pc.SetLocalDescription(answer)
	}
	if err != nil {
		m.Log.Warn("answer failed", "viewer", viewer, "err", err)
		pc.Close()
		return
	}
	m.mu.Lock()
	m.peers[viewer] = p
	queued := m.pending[viewer]
	delete(m.pending, viewer)
	m.mu.Unlock()
	m.send("SDP_ANSWER", viewer, answer)
	for _, c := range queued {
		_ = pc.AddICECandidate(c)
	}
	m.Log.Info("answered a viewer", "viewer", viewer)
}

func (m *Master) onCandidate(viewer string, payload []byte) {
	var c webrtc.ICECandidateInit
	if err := json.Unmarshal(payload, &c); err != nil || c.Candidate == "" {
		return
	}
	m.mu.Lock()
	p := m.peers[viewer]
	if p == nil {
		if q := m.pending[viewer]; len(q) < 50 {
			m.pending[viewer] = append(q, c)
		}
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()
	if err := p.pc.AddICECandidate(c); err != nil {
		m.Log.Debug("bad candidate", "viewer", viewer, "err", err)
	}
}

// readRTCP watches for the viewer asking for a keyframe (PLI/FIR: it joined
// mid-stream or lost packets it couldn't recover).
func (m *Master) readRTCP(sender *webrtc.RTPSender) {
	for {
		pkts, _, err := sender.ReadRTCP()
		if err != nil {
			return
		}
		for _, pkt := range pkts {
			switch pkt.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				m.requestKeyframe(false)
			}
		}
	}
}

// requestKeyframe asks garaged's encoder for an IDR now, at most twice a
// second (force skips the limit, for a viewer that just connected).
func (m *Master) requestKeyframe(force bool) {
	now := time.Now().UnixMilli()
	last := m.lastKeyReq.Load()
	if !force && now-last < 500 {
		return
	}
	if m.lastKeyReq.CompareAndSwap(last, now) {
		m.Event("keyframe", nil)
	}
}

func (m *Master) logRoute(p *peer) {
	if pair, err := p.pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair(); err == nil && pair != nil {
		m.Log.Info("viewer route", "viewer", p.id, "local", pair.Local.Typ.String(), "remote", pair.Remote.Typ.String(),
			"protocol", pair.Local.Protocol.String())
	}
}

func (m *Master) drop(p *peer) {
	if !p.closed.CompareAndSwap(false, true) {
		return
	}
	m.mu.Lock()
	if m.peers[p.id] == p {
		delete(m.peers, p.id)
	}
	m.mu.Unlock()
	if p.connected.Load() {
		m.connected.Add(-1)
		m.peersChanged()
	}
	go p.pc.Close()
}

func (m *Master) peersChanged() {
	m.Event("peers", map[string]any{"count": m.connected.Load()})
}

func (m *Master) closeAll() {
	m.mu.Lock()
	all := make([]*peer, 0, len(m.peers))
	for _, p := range m.peers {
		all = append(all, p)
	}
	m.mu.Unlock()
	for _, p := range all {
		m.drop(p)
	}
}

// WriteFrame sends a frame to every connected viewer. A viewer gets nothing
// until the first keyframe after it connected, so its first picture is
// whole rather than grey smears. Call from one goroutine only.
func (m *Master) WriteFrame(f Frame, d time.Duration) {
	m.mu.Lock()
	peers := make([]*peer, 0, len(m.peers))
	for _, p := range m.peers {
		peers = append(peers, p)
	}
	m.mu.Unlock()
	for _, p := range peers {
		if !p.connected.Load() || p.closed.Load() {
			continue
		}
		if !p.started {
			if !f.Key {
				m.requestKeyframe(false)
				continue
			}
			p.started = true
		}
		if err := p.track.WriteSample(media.Sample{Data: f.Data, Duration: d}); err != nil {
			m.Log.Debug("write sample", "viewer", p.id, "err", err)
		}
	}
}

// SameSession reports whether two offers are the same ICE session (same
// ice-ufrag), even if one has more candidates in it than the other: a viewer
// re-sending its offer, not reconnecting.
func SameSession(a, b string) bool {
	ua, ub := iceUfrag(a), iceUfrag(b)
	if ua == "" || ub == "" {
		return a == b
	}
	return ua == ub
}

func iceUfrag(sdp string) string {
	for _, line := range strings.Split(sdp, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "a=ice-ufrag:"); ok {
			return v
		}
	}
	return ""
}

// UsableInterface says whether ICE may gather candidates on an interface.
func UsableInterface(name string) bool {
	for _, p := range []string{"tailscale", "docker", "veth", "br-", "lo"} {
		if strings.HasPrefix(name, p) {
			return false
		}
	}
	return true
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
